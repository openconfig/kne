// Copyright 2021 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package topo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/openconfig/gnmi/errdiff"
	cpb "github.com/openconfig/kne/proto/controller"
	epb "github.com/openconfig/kne/proto/event"
	tpb "github.com/openconfig/kne/proto/topo"
	topologyv1 "github.com/openconfig/kne/third_party/meshnet/api/types/v1beta1"
	"github.com/openconfig/kne/topo/node"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"
	dfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktest "k8s.io/client-go/testing"
)

func TestLoad(t *testing.T) {
	tests := []struct {
		desc    string
		path    string
		wantErr bool
	}{{
		desc: "pb",
		path: "testdata/valid_topo.pb.txt",
	}, {
		desc: "yaml",
		path: "testdata/valid_topo.yaml",
	}, {
		desc:    "pb invalid",
		path:    "testdata/invalid_topo.pb.txt",
		wantErr: true,
	}, {
		desc:    "yaml invalid",
		path:    "testdata/invalid_topo.yaml",
		wantErr: true,
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			_, err := Load(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

type configurable struct {
	*node.Impl
}

func (c *configurable) ConfigPush(_ context.Context, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if string(b) == "error" {
		return fmt.Errorf("error")
	}
	return nil
}

func (c *configurable) ValidateConstraints() error {
	if len(c.Proto.HostConstraints) != 0 {
		return fmt.Errorf("fake error for host constraints")
	}
	return nil
}

func NewConfigurable(impl *node.Impl) (node.Node, error) {
	return &configurable{Impl: impl}, nil
}

type loopbackable struct {
	*node.Impl
}

func (l *loopbackable) BackToBackLoop() bool {
	return true
}

func NewLoopbackable(impl *node.Impl) (node.Node, error) {
	return &loopbackable{Impl: impl}, nil
}

type notConfigurable struct {
	*node.Impl
}

type resettable struct {
	*node.Impl
	rErr string
}

func (r *resettable) ResetCfg(_ context.Context) error {
	if r.rErr != "" {
		return fmt.Errorf("%s", r.rErr)
	}
	return nil
}

type notResettable struct {
	*node.Impl
}

type certable struct {
	*node.Impl
	proto *tpb.Node
	gErr  string
}

func (c *certable) GetProto() *tpb.Node {
	return c.proto
}

func (c *certable) GenerateSelfSigned(_ context.Context) error {
	if c.gErr != "" {
		return fmt.Errorf("%s", c.gErr)
	}
	return nil
}

type notCertable struct {
	*node.Impl
	proto *tpb.Node
}

func (nc *notCertable) GetProto() *tpb.Node {
	return nc.proto
}

func init() {
	node.Vendor(tpb.Vendor(1001), NewConfigurable)
	node.Vendor(tpb.Vendor(1002), NewConfigurable)
	node.Vendor(tpb.Vendor(1003), NewConfigurable)
	node.Vendor(tpb.Vendor(1004), NewConfigurable)
	node.Vendor(tpb.Vendor(1005), NewConfigurable)
	node.Vendor(tpb.Vendor(1006), NewLoopbackable)
}

func TestNew(t *testing.T) {
	tf := dfake.NewSimpleDynamicClient(topologyv1.Scheme)
	opts := []Option{
		WithClusterConfig(&rest.Config{}),
		WithKubeClient(kfake.NewSimpleClientset()),
		WithDynamicClient(tf),
	}
	tests := []struct {
		desc      string
		topo      *tpb.Topology
		wantNodes []string
		wantErr   string
	}{{
		desc: "success",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		wantNodes: []string{"r1", "r2"},
	}, {
		desc:    "nil topo",
		wantErr: "topology cannot be nil",
	}, {
		desc: "load err - missing a node",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		wantErr: "missing node",
	}, {
		desc: "load err - missing z node",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		wantErr: "missing node",
	}, {
		desc: "load err - a node already connected",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth2",
				},
			},
		},
		wantErr: "already connected",
	}, {
		desc: "load err - z node already connected",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
				{
					ANode: "r1",
					AInt:  "eth2",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		wantErr: "already connected",
	}, {
		desc: "load err - load node",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor_UNKNOWN,
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
			},
		},
		wantErr: "failed to load",
	}, {
		desc: "link err - loopback",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1001),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r1",
					ZInt:  "eth2",
				},
			},
		},
		wantErr: "invalid link",
	}, {
		desc: "loopback supported",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1006),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r1",
					ZInt:  "eth2",
				},
			},
		},
		wantNodes: []string{"r1"},
	}, {
		desc: "valid resource constraints",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:        "r1",
					Vendor:      tpb.Vendor_HOST,
					Constraints: map[string]string{"cpu": "500m", "memory": "1Gi"},
				},
			},
		},
		wantNodes: []string{"r1"},
	}, {
		desc: "invalid memory constraint",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:        "r1",
					Vendor:      tpb.Vendor_HOST,
					Constraints: map[string]string{"memory": "1GB"},
				},
			},
		},
		wantErr: `node "r1" has invalid memory constraint "1GB"`,
	}, {
		desc: "invalid cpu constraint",
		topo: &tpb.Topology{
			Nodes: []*tpb.Node{
				{
					Name:        "r1",
					Vendor:      tpb.Vendor_HOST,
					Constraints: map[string]string{"cpu": "2 cores"},
				},
			},
		},
		wantErr: `node "r1" has invalid cpu constraint "2 cores"`,
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			m, err := New(tt.topo, opts...)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Errorf("New() unexpected err: %s", s)
			}
			if err != nil {
				return
			}
			var got []string
			for n := range m.nodes {
				got = append(got, n)
			}
			if s := cmp.Diff(tt.wantNodes, got, cmpopts.SortSlices(func(a, b string) bool { return a < b })); s != "" {
				t.Errorf("New() nodes unexpected diff (-want +got):\n%s", s)
			}
		})
	}
}

type fakeMetricsReporter struct {
	reportStartErr, reportEndErr error
}

func (f *fakeMetricsReporter) Close() error {
	return nil
}

func (f *fakeMetricsReporter) ReportCreateTopologyStart(_ context.Context, _ *epb.Topology) (string, error) {
	return "fake-uuid", f.reportStartErr
}

func (f *fakeMetricsReporter) ReportCreateTopologyEnd(_ context.Context, _ string, _ error) error {
	return f.reportEndErr
}

func TestCreate(t *testing.T) {
	ctx := context.Background()

	origKindClusterIsKind := kindClusterIsKind
	defer func() {
		kindClusterIsKind = origKindClusterIsKind
	}()
	kindClusterIsKind = func() (bool, error) {
		return false, nil
	}

	origNewMetricsReporter := newMetricsReporter
	defer func() {
		newMetricsReporter = origNewMetricsReporter
	}()
	newMetricsReporter = func(_ context.Context, _, _ string) (metricsReporter, error) {
		return &fakeMetricsReporter{reportStartErr: errors.New("start err"), reportEndErr: errors.New("end err")}, nil
	}

	tests := []struct {
		desc    string
		topo    *tpb.Topology
		timeout time.Duration
		opts    []Option
		wantErr string
	}{{
		desc: "success",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
					Config: &tpb.Config{},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
					Config: &tpb.Config{},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
	}, {
		desc: "success single DUT without links",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
					Config: &tpb.Config{},
				},
			},
			Links: []*tpb.Link{},
		},
	}, {
		desc: "success multi DUT without links",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
					Config: &tpb.Config{},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
					},
					Config: &tpb.Config{},
				},
			},
			Links: []*tpb.Link{},
		},
	}, {
		desc: "success with hanging pod + timeout",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "hanging",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
					Config: &tpb.Config{},
				},
			},
		},
		timeout: time.Second,
	}, {
		desc: "success with hanging service + timeout",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "hanging-service",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
					},
					Config: &tpb.Config{},
				},
			},
		},
		timeout: time.Second,
	}, {
		desc: "pod failed to start",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "bad",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
					Config: &tpb.Config{},
				},
			},
		},
		wantErr: `node "bad" (vendor: "1002", model: ""): status FAILED`,
	}, {
		desc: "failed to report metrics, create still passes",
		opts: []Option{WithUsageReporting(true, "", "")},
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
					Config: &tpb.Config{},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
					Config: &tpb.Config{},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
	}, {
		desc: "failed node validation",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{{
				Name:   "r1",
				Vendor: tpb.Vendor(1002),
				Services: map[uint32]*tpb.Service{
					1000: {
						Name: "ssh",
					},
				},
				Config:          &tpb.Config{},
				HostConstraints: []*tpb.HostConstraint{{Constraint: &tpb.HostConstraint_KernelConstraint{}}},
			}},
		},
		wantErr: "failed to validate node",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tf := dfake.NewSimpleDynamicClient(topologyv1.Scheme)
			kf := kfake.NewSimpleClientset()
			kf.PrependReactor("get", "pods", func(action ktest.Action) (bool, runtime.Object, error) {
				gAction, ok := action.(ktest.GetAction)
				if !ok {
					return false, nil, nil
				}
				p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: gAction.GetName()}}
				switch p.Name {
				default:
					p.Status.Phase = corev1.PodRunning
					p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				case "bad":
					p.Status.Phase = corev1.PodFailed
				case "hanging":
					p.Status.Phase = corev1.PodPending
				}
				return true, p, nil
			})
			kf.PrependReactor("create", "services", func(action ktest.Action) (bool, runtime.Object, error) {
				cAction, ok := action.(ktest.CreateAction)
				if !ok {
					return false, nil, nil
				}
				s, ok := cAction.GetObject().(*corev1.Service)
				if !ok {
					return false, nil, nil
				}
				if s.Spec.Type == corev1.ServiceTypeLoadBalancer && !strings.Contains(s.Name, "hanging-service") {
					s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "1.2.3.4"}}
				}
				return false, nil, nil
			})

			opts := []Option{
				WithClusterConfig(&rest.Config{}),
				WithKubeClient(kf),
				WithDynamicClient(tf),
			}
			opts = append(opts, tt.opts...)
			m, err := New(tt.topo, opts...)
			if err != nil {
				t.Fatalf("New() failed to create new topology manager: %v", err)
			}
			err = m.Create(ctx, tt.timeout)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Errorf("Create() unexpected err: %s", s)
			}
		})
	}
}

// TestCreateWatcherNamespaceScope verifies that Create only fails on pod and
// event failures in the topology namespace.
func TestCreateWatcherNamespaceScope(t *testing.T) {
	ctx := context.Background()

	origKindClusterIsKind := kindClusterIsKind
	defer func() {
		kindClusterIsKind = origKindClusterIsKind
	}()
	kindClusterIsKind = func() (bool, error) {
		return false, nil
	}

	const topoName = "test"

	failedPod := func(ns, name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodFailed,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: name,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: 143, Reason: "Error"},
					},
				}},
			},
		}
	}
	insufficientMemoryEvent := func(ns string) *corev1.Event {
		return &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "lemming.scheduling",
				Namespace:         ns,
				CreationTimestamp: metav1.NewTime(time.Now().Add(time.Hour)),
			},
			Reason:  "FailedScheduling",
			Message: "0/1 nodes are available: 1 Insufficient memory.",
		}
	}

	tests := []struct {
		desc string
		// Only delivered to watches in the object's namespace or all namespaces.
		watchPods   []*corev1.Pod
		watchEvents []*corev1.Event
		wantErr     string
	}{{
		desc:      "failed pod in another topology namespace is ignored",
		watchPods: []*corev1.Pod{failedPod("other-topology", "lemming")},
	}, {
		desc:        "insufficient memory event in another namespace is ignored",
		watchEvents: []*corev1.Event{insufficientMemoryEvent("other-topology")},
	}, {
		desc:      "failed pod in own namespace still fails create",
		watchPods: []*corev1.Pod{failedPod(topoName, "r9")},
		wantErr:   "Pod r9 failed to deploy",
	}, {
		desc:        "insufficient memory event in own namespace still fails create",
		watchEvents: []*corev1.Event{insufficientMemoryEvent(topoName)},
		wantErr:     "Insufficient memory",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tf := dfake.NewSimpleDynamicClient(topologyv1.Scheme)
			kf := kfake.NewSimpleClientset()
			kf.PrependWatchReactor("pods", func(action ktest.Action) (bool, watch.Interface, error) {
				fw := watch.NewFakeWithChanSize(len(tt.watchPods), false)
				for _, p := range tt.watchPods {
					if ns := action.GetNamespace(); ns == "" || ns == p.Namespace {
						fw.Add(p.DeepCopy())
					}
				}
				return true, fw, nil
			})
			kf.PrependWatchReactor("events", func(action ktest.Action) (bool, watch.Interface, error) {
				fw := watch.NewFakeWithChanSize(len(tt.watchEvents), false)
				for _, e := range tt.watchEvents {
					if ns := action.GetNamespace(); ns == "" || ns == e.Namespace {
						fw.Add(e.DeepCopy())
					}
				}
				return true, fw, nil
			})
			// Keep the pod Pending briefly so the watchers process their events.
			start := time.Now()
			kf.PrependReactor("get", "pods", func(action ktest.Action) (bool, runtime.Object, error) {
				gAction, ok := action.(ktest.GetAction)
				if !ok {
					return false, nil, nil
				}
				p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: gAction.GetName(), Namespace: gAction.GetNamespace()}}
				if time.Since(start) < 300*time.Millisecond {
					p.Status.Phase = corev1.PodPending
				} else {
					p.Status.Phase = corev1.PodRunning
					p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				}
				return true, p, nil
			})
			kf.PrependReactor("create", "services", func(action ktest.Action) (bool, runtime.Object, error) {
				cAction, ok := action.(ktest.CreateAction)
				if !ok {
					return false, nil, nil
				}
				if s, ok := cAction.GetObject().(*corev1.Service); ok && s.Spec.Type == corev1.ServiceTypeLoadBalancer {
					s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "1.2.3.4"}}
				}
				return false, nil, nil
			})

			topo := &tpb.Topology{
				Name: topoName,
				Nodes: []*tpb.Node{{
					Name:     "r1",
					Vendor:   tpb.Vendor(1002),
					Services: map[uint32]*tpb.Service{1000: {Name: "ssh"}},
					Config:   &tpb.Config{},
				}},
			}
			m, err := New(topo, WithClusterConfig(&rest.Config{}), WithKubeClient(kf), WithDynamicClient(tf))
			if err != nil {
				t.Fatalf("New() failed to create new topology manager: %v", err)
			}
			err = m.Create(ctx, 10*time.Second)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Errorf("Create() unexpected err: %s", s)
			}
		})
	}
}

type fakeWatch struct {
	ch       chan watch.Event
	done     chan struct{}
	stopOnce sync.Once
	stopped  atomic.Bool
}

func (f *fakeWatch) Stop() {
	f.stopOnce.Do(func() {
		f.stopped.Store(true)
		close(f.done)
	})
}

func (f *fakeWatch) ResultChan() <-chan watch.Event {
	return f.ch
}

func TestDelete(t *testing.T) {
	ctx := context.Background()

	failWatchEvents := []watch.Event{
		{
			Type: watch.Deleted,
			Object: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "nonexistent",
				},
			},
		},
		{
			Type: watch.Added,
			Object: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
		},
	}
	passWatchEvents := append(slices.Clone(failWatchEvents),
		watch.Event{
			Type: watch.Deleted,
			Object: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
		},
	)

	origDeleteWatchTimeout := deleteWatchTimeout
	t.Cleanup(func() {
		deleteWatchTimeout = origDeleteWatchTimeout
	})

	tests := []struct {
		desc                  string
		topo                  *tpb.Topology
		k8sObjects            []runtime.Object
		skipWait              bool
		watchTimeout          time.Duration
		watchEvents           []watch.Event
		watchErr              error
		closeWatch            bool
		getNSErr              error
		deleteNSErr           error
		wantWatchStopped      bool
		wantWatchBeforeDelete bool
		wantErr               string
	}{{
		desc: "delete a non-existent topo",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		skipWait: true,
		wantErr:  "does not exist in cluster",
	}, {
		desc: "delete - namespace get error not reported as non-existent topo",
		topo: &tpb.Topology{
			Name: "test",
		},
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
		},
		skipWait: true,
		getNSErr: errors.New("connection refused"),
		wantErr:  `failed to get namespace for topology "test": connection refused`,
	}, {
		desc: "delete an existing topo",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
			},
		},
		skipWait: true,
	}, {
		desc: "delete with watch",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
			},
		},
		watchEvents:           passWatchEvents,
		wantWatchStopped:      true,
		wantWatchBeforeDelete: true,
	}, {
		desc: "delete with watch - bad events",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
			},
		},
		watchTimeout:          10 * time.Millisecond,
		watchEvents:           failWatchEvents,
		wantWatchStopped:      true,
		wantWatchBeforeDelete: true,
		wantErr:               "context canceled before namespace deleted",
	}, {
		desc: "delete without watch - bad events",
		topo: &tpb.Topology{
			Name: "test",
			Nodes: []*tpb.Node{
				{
					Name:   "r1",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						1000: {
							Name: "ssh",
						},
					},
				},
				{
					Name:   "r2",
					Vendor: tpb.Vendor(1003),
					Services: map[uint32]*tpb.Service{
						2000: {
							Name: "grpc",
						},
						3000: {
							Name: "gnmi",
						},
					},
				},
			},
			Links: []*tpb.Link{
				{
					ANode: "r1",
					AInt:  "eth1",
					ZNode: "r2",
					ZInt:  "eth1",
				},
			},
		},
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
			},
		},
		skipWait:    true,
		watchEvents: failWatchEvents,
	}, {
		desc: "delete with watch - namespace delete error",
		topo: &tpb.Topology{
			Name: "test",
		},
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
		},
		watchEvents:           passWatchEvents,
		deleteNSErr:           errors.New("delete failed"),
		wantWatchStopped:      true,
		wantWatchBeforeDelete: true,
		wantErr:               `failed to delete namespace "test": delete failed`,
	}, {
		desc: "delete with watch - watch error",
		topo: &tpb.Topology{
			Name: "test",
		},
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
		},
		watchErr: errors.New("watch failed"),
		wantErr:  `failed to wait for namespace "test" deletion: watch failed`,
	}, {
		desc: "delete with watch - closed watch channel",
		topo: &tpb.Topology{
			Name: "test",
		},
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
		},
		closeWatch:            true,
		wantWatchStopped:      true,
		wantWatchBeforeDelete: true,
		wantErr:               "no more watch events",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if tt.watchTimeout > 0 {
				deleteWatchTimeout = tt.watchTimeout
			} else {
				deleteWatchTimeout = 5 * time.Second
			}

			tf := dfake.NewSimpleDynamicClient(topologyv1.Scheme)
			kf := kfake.NewSimpleClientset(tt.k8sObjects...)
			var (
				fw         *fakeWatch
				feederDone chan struct{}
			)
			kf.PrependWatchReactor("*", func(action ktest.Action) (bool, watch.Interface, error) {
				if tt.watchErr != nil {
					return true, nil, tt.watchErr
				}
				fw = &fakeWatch{
					ch:   make(chan watch.Event, 1),
					done: make(chan struct{}),
				}
				feederDone = make(chan struct{})
				go func() {
					defer close(feederDone)
					if tt.closeWatch {
						close(fw.ch)
						return
					}
					for _, e := range tt.watchEvents {
						select {
						case fw.ch <- e:
						case <-fw.done:
							return
						}
					}
				}()
				return true, fw, nil
			})
			if tt.getNSErr != nil {
				kf.PrependReactor("get", "namespaces", func(action ktest.Action) (bool, runtime.Object, error) {
					return true, nil, tt.getNSErr
				})
			}
			if tt.deleteNSErr != nil {
				kf.PrependReactor("delete", "namespaces", func(action ktest.Action) (bool, runtime.Object, error) {
					return true, nil, tt.deleteNSErr
				})
			}
			opts := []Option{
				WithClusterConfig(&rest.Config{}),
				WithKubeClient(kf),
				WithDynamicClient(tf),
				WithSkipDeleteWait(tt.skipWait),
			}
			m, err := New(tt.topo, opts...)
			if err != nil {
				t.Fatalf("New() failed to create new topology manager: %v", err)
			}
			err = m.Delete(ctx)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Errorf("Delete() unexpected err: %s", s)
			}
			if tt.getNSErr != nil && !errors.Is(err, tt.getNSErr) {
				t.Errorf("Delete() err %v does not wrap %v", err, tt.getNSErr)
			}
			if tt.wantWatchStopped {
				if fw == nil {
					t.Fatalf("expected namespace watch to be created, got nil")
				}
				if !fw.stopped.Load() {
					t.Errorf("expected namespace watch Stop() to be called")
				}
				select {
				case <-feederDone:
				case <-time.After(time.Second):
					t.Errorf("watch feeder goroutine did not exit after Delete()")
				}
			} else if fw != nil {
				t.Errorf("expected no namespace watch to be created")
			}
			if tt.wantWatchBeforeDelete {
				watchIdx, deleteIdx := -1, -1
				for i, a := range kf.Actions() {
					if a.GetResource().Resource != "namespaces" {
						continue
					}
					if a.GetVerb() == "watch" && watchIdx == -1 {
						watchIdx = i
					}
					if a.GetVerb() == "delete" && deleteIdx == -1 {
						deleteIdx = i
					}
				}
				if watchIdx == -1 || deleteIdx == -1 || watchIdx >= deleteIdx {
					t.Errorf("expected namespace watch before delete, got watchIdx=%d deleteIdx=%d", watchIdx, deleteIdx)
				}
			}
		})
	}
}

func TestShow(t *testing.T) {
	ctx := context.Background()
	topo := &tpb.Topology{
		Name: "test",
		Nodes: []*tpb.Node{
			{
				Name:   "r1",
				Vendor: tpb.Vendor(1004),
				Services: map[uint32]*tpb.Service{
					22: {
						Name: "ssh",
					},
				},
			},
			{
				Name:   "r2",
				Vendor: tpb.Vendor(1004),
				Services: map[uint32]*tpb.Service{
					9337: {
						Name: "grpc",
					},
					9339: {
						Name: "gnmi",
					},
				},
			},
			{
				Name:   "r3",
				Vendor: tpb.Vendor(1004),
			},
		},
	}

	wantTopo := proto.Clone(topo).(*tpb.Topology)
	wantTopo.Nodes[0].PodIp = "10.0.1.1"
	wantTopo.Nodes[0].Services[22].Inside = 22
	wantTopo.Nodes[0].Services[22].InsideIp = "10.1.1.1"
	wantTopo.Nodes[0].Services[22].Outside = 22
	wantTopo.Nodes[0].Services[22].OutsideIp = "192.168.16.50"
	wantTopo.Nodes[0].Services[22].NodePort = 20001
	wantTopo.Nodes[0].Services[22].Type = tpb.Service_LOAD_BALANCER
	wantTopo.Nodes[1].PodIp = "10.0.1.2"
	wantTopo.Nodes[1].Services[9337].Inside = 9337
	wantTopo.Nodes[1].Services[9337].InsideIp = "10.1.1.2"
	wantTopo.Nodes[1].Services[9337].Outside = 9337
	wantTopo.Nodes[1].Services[9337].OutsideIp = "192.168.16.51"
	wantTopo.Nodes[1].Services[9337].NodePort = 20002
	wantTopo.Nodes[1].Services[9337].Type = tpb.Service_LOAD_BALANCER
	wantTopo.Nodes[1].Services[9339].Inside = 9339
	wantTopo.Nodes[1].Services[9339].InsideIp = "10.1.1.2"
	wantTopo.Nodes[1].Services[9339].Outside = 9339
	wantTopo.Nodes[1].Services[9339].OutsideIp = "192.168.16.51"
	wantTopo.Nodes[1].Services[9339].NodePort = 20003
	wantTopo.Nodes[1].Services[9339].Type = tpb.Service_LOAD_BALANCER
	wantTopo.Nodes[2].PodIp = "10.0.1.3"

	topoRemapPorts := proto.Clone(wantTopo).(*tpb.Topology)
	topoRemapPorts.Nodes[1].Services[9337].Inside = 9339
	wantTopoRemapPorts := proto.Clone(topoRemapPorts).(*tpb.Topology)

	topoNodePort := proto.Clone(wantTopo).(*tpb.Topology)
	topoNodePort.Nodes[0].Services[22].Type = tpb.Service_NODE_PORT
	topoNodePort.Nodes[0].Services[22].OutsideIp = ""
	wantTopoNodePort := proto.Clone(topoNodePort).(*tpb.Topology)

	wantTopoPodUnhealthy := proto.Clone(wantTopo).(*tpb.Topology)
	wantTopoPodUnhealthy.Nodes[0].PodIp = ""

	tests := []struct {
		desc       string
		k8sObjects []runtime.Object
		want       *cpb.ShowTopologyResponse
		wantErr    string
	}{{
		desc: "success",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.1",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r2",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.2",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r3",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.3",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r1",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.1",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "ssh",
						Protocol:   "TCP",
						Port:       22,
						TargetPort: intstr.FromInt(22),
						NodePort:   20001,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.50",
						}},
					},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r2",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.2",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "grpc",
						Protocol:   "TCP",
						Port:       9337,
						TargetPort: intstr.FromInt(9337),
						NodePort:   20002,
					}, {
						Name:       "gnmi",
						Protocol:   "TCP",
						Port:       9339,
						TargetPort: intstr.FromInt(9339),
						NodePort:   20003,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.51",
						}},
					},
				},
			},
		},
		want: &cpb.ShowTopologyResponse{
			State:    cpb.TopologyState_TOPOLOGY_STATE_RUNNING,
			Topology: wantTopo,
		},
	}, {
		desc: "success with nodeport service",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.1",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r2",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.2",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r3",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.3",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r1",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.1",
					Type:      corev1.ServiceTypeNodePort,
					Ports: []corev1.ServicePort{{
						Name:       "ssh",
						Protocol:   "TCP",
						Port:       22,
						TargetPort: intstr.FromInt(22),
						NodePort:   20001,
					}},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r2",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.2",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "grpc",
						Protocol:   "TCP",
						Port:       9337,
						TargetPort: intstr.FromInt(9337),
						NodePort:   20002,
					}, {
						Name:       "gnmi",
						Protocol:   "TCP",
						Port:       9339,
						TargetPort: intstr.FromInt(9339),
						NodePort:   20003,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.51",
						}},
					},
				},
			},
		},
		want: &cpb.ShowTopologyResponse{
			State:    cpb.TopologyState_TOPOLOGY_STATE_RUNNING,
			Topology: wantTopoNodePort,
		},
	}, {
		desc: "success with remapped ports",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.1",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r2",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.2",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r3",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.3",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r1",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.1",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "ssh",
						Protocol:   "TCP",
						Port:       22,
						TargetPort: intstr.FromInt(22),
						NodePort:   20001,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.50",
						}},
					},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r2",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.2",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "grpc",
						Protocol:   "TCP",
						Port:       9337,
						TargetPort: intstr.FromInt(9339),
						NodePort:   20002,
					}, {
						Name:       "gnmi",
						Protocol:   "TCP",
						Port:       9339,
						TargetPort: intstr.FromInt(9339),
						NodePort:   20003,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.51",
						}},
					},
				},
			},
		},
		want: &cpb.ShowTopologyResponse{
			State:    cpb.TopologyState_TOPOLOGY_STATE_RUNNING,
			Topology: wantTopoRemapPorts,
		},
	}, {
		desc: "no pods",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r1",
					Namespace: "test",
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r2",
					Namespace: "test",
				},
			},
		},
		wantErr: "could not get pods",
	}, {
		desc: "no services",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r2",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r3",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
		},
		wantErr: "could not get services",
	}, {
		desc: "success - loading",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r2",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.2",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r3",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.3",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r1",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.1",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "ssh",
						Protocol:   "TCP",
						Port:       22,
						TargetPort: intstr.FromInt(22),
						NodePort:   20001,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.50",
						}},
					},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r2",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.2",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "grpc",
						Protocol:   "TCP",
						Port:       9337,
						TargetPort: intstr.FromInt(9337),
						NodePort:   20002,
					}, {
						Name:       "gnmi",
						Protocol:   "TCP",
						Port:       9339,
						TargetPort: intstr.FromInt(9339),
						NodePort:   20003,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.51",
						}},
					},
				},
			},
		},
		want: &cpb.ShowTopologyResponse{
			State:    cpb.TopologyState_TOPOLOGY_STATE_CREATING,
			Topology: wantTopoPodUnhealthy,
		},
	}, {
		desc: "success - unhealthy",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
				Status: corev1.PodStatus{Phase: corev1.PodFailed},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r2",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.2",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r3",
					Namespace: "test",
				},
				Status: corev1.PodStatus{
					PodIP:      "10.0.1.3",
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r1",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.1",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "ssh",
						Protocol:   "TCP",
						Port:       22,
						TargetPort: intstr.FromInt(22),
						NodePort:   20001,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.50",
						}},
					},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r2",
					Namespace: "test",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.1.1.2",
					Type:      "LoadBalancer",
					Ports: []corev1.ServicePort{{
						Name:       "grpc",
						Protocol:   "TCP",
						Port:       9337,
						TargetPort: intstr.FromInt(9337),
						NodePort:   20002,
					}, {
						Name:       "gnmi",
						Protocol:   "TCP",
						Port:       9339,
						TargetPort: intstr.FromInt(9339),
						NodePort:   20003,
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.16.51",
						}},
					},
				},
			},
		},
		want: &cpb.ShowTopologyResponse{
			State:    cpb.TopologyState_TOPOLOGY_STATE_ERROR,
			Topology: wantTopoPodUnhealthy,
		},
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tf := dfake.NewSimpleDynamicClient(topologyv1.Scheme)
			opts := []Option{
				WithClusterConfig(&rest.Config{}),
				WithKubeClient(kfake.NewSimpleClientset(tt.k8sObjects...)),
				WithDynamicClient(tf),
			}
			tTopo := proto.Clone(topo).(*tpb.Topology)
			m, err := New(tTopo, opts...)
			if err != nil {
				t.Fatalf("New() failed to create new topology manager: %v", err)
			}
			got, err := m.Show(ctx)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Fatalf("Show() unexpected err: %s", s)
			}
			if tt.wantErr != "" {
				return
			}
			if s := cmp.Diff(tt.want, got, protocmp.Transform()); s != "" {
				t.Fatalf("Show() unexpected diff (-want +got):\n%s", s)
			}
		})
	}
}

func TestResources(t *testing.T) {
	ctx := context.Background()
	topo := &tpb.Topology{
		Name: "test",
		Nodes: []*tpb.Node{
			{
				Name:   "r1",
				Vendor: tpb.Vendor(1005),
				Services: map[uint32]*tpb.Service{
					1000: {
						Name: "ssh",
					},
				},
			},
			{
				Name:   "r2",
				Vendor: tpb.Vendor(1005),
				Services: map[uint32]*tpb.Service{
					2000: {
						Name: "grpc",
					},
					3000: {
						Name: "gnmi",
					},
				},
			},
		},
	}
	tests := []struct {
		desc        string
		k8sObjects  []runtime.Object
		topoObjects []runtime.Object
		want        *Resources
		wantErr     string
	}{{
		desc: "success",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r2",
					Namespace: "test",
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r1",
					Namespace: "test",
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r2",
					Namespace: "test",
				},
			},
		},
		topoObjects: []runtime.Object{
			&topologyv1.Topology{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "t1",
					Namespace: "test",
				},
			},
		},
		want: &Resources{
			Pods: map[string][]*corev1.Pod{
				"r1": {{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "r1",
						Namespace: "test",
					},
				}},
				"r2": {{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "r2",
						Namespace: "test",
					},
				}},
			},
			Services: map[string][]*corev1.Service{
				"r1": {{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "service-r1",
						Namespace: "test",
					},
				}},
				"r2": {{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "service-r2",
						Namespace: "test",
					},
				}},
			},
			ConfigMaps: map[string]*corev1.ConfigMap{},
			Topologies: map[string]*topologyv1.Topology{
				"t1": {
					TypeMeta: metav1.TypeMeta{
						Kind:       "Topology",
						APIVersion: "networkop.co.uk/v1beta1",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "t1",
						Namespace: "test",
					},
				},
			},
		},
	}, {
		desc: "no pods",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r1",
					Namespace: "test",
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-r2",
					Namespace: "test",
				},
			},
		},
		wantErr: "could not get pods",
	}, {
		desc: "no services",
		k8sObjects: []runtime.Object{
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r1",
					Namespace: "test",
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "r2",
					Namespace: "test",
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
		},
		wantErr: "could not get services",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tf := dfake.NewSimpleDynamicClient(topologyv1.Scheme, tt.topoObjects...)
			opts := []Option{
				WithClusterConfig(&rest.Config{}),
				WithKubeClient(kfake.NewSimpleClientset(tt.k8sObjects...)),
				WithDynamicClient(tf),
			}
			tTopo := proto.Clone(topo).(*tpb.Topology)
			m, err := New(tTopo, opts...)
			if err != nil {
				t.Fatalf("New() failed to create new topology manager: %v", err)
			}
			got, err := m.Resources(ctx)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Errorf("Resources() unexpected err: %s", s)
			}
			if s := cmp.Diff(tt.want, got); s != "" {
				t.Errorf("Resources() unexpected diff (-want +got):\n%s", s)
			}
		})
	}
}

func TestNodes(t *testing.T) {
	aNode := &configurable{}
	bNode := &configurable{}
	cNode := &configurable{}
	tests := []struct {
		desc string
		want map[string]node.Node
	}{{
		desc: "non-zero nodes",
		want: map[string]node.Node{
			"a": aNode,
			"b": bNode,
			"c": cNode,
		},
	}, {
		desc: "zero nodes",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			m := &Manager{nodes: tt.want}
			got := m.Nodes()
			if s := cmp.Diff(tt.want, got); s != "" {
				t.Errorf("Nodes() unexpected diff: %s", s)
			}
		})
	}
}

func TestConfigPush(t *testing.T) {
	m := &Manager{
		nodes: map[string]node.Node{
			"configurable":     &configurable{},
			"not_configurable": &notConfigurable{},
		},
	}
	tests := []struct {
		desc    string
		name    string
		cfg     io.Reader
		wantErr string
	}{{
		desc: "configurable good config",
		name: "configurable",
		cfg:  bytes.NewReader([]byte("good config")),
	}, {
		desc:    "configurable bad config",
		name:    "configurable",
		cfg:     bytes.NewReader([]byte("error")),
		wantErr: "error",
	}, {
		desc:    "not configurable",
		name:    "not_configurable",
		wantErr: "does not implement ConfigPusher interface",
	}, {
		desc:    "node not found",
		name:    "nonexistent",
		wantErr: "not found",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			err := m.ConfigPush(context.Background(), tt.name, tt.cfg)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Errorf("ConfigPush() unexpected error: %s", s)
			}
		})
	}
}

func TestResetCfg(t *testing.T) {
	m := &Manager{
		nodes: map[string]node.Node{
			"resettable":     &resettable{},
			"resettable_err": &resettable{rErr: "failed to reset"},
			"not_resettable": &notResettable{},
		},
	}
	tests := []struct {
		desc    string
		name    string
		wantErr string
	}{{
		desc: "resettable",
		name: "resettable",
	}, {
		desc:    "resettable failure",
		name:    "resettable_err",
		wantErr: "failed to reset",
	}, {
		desc:    "not resettable",
		name:    "not_resettable",
		wantErr: "does not implement Resetter interface",
	}, {
		desc:    "node not found",
		name:    "nonexistent",
		wantErr: "not found",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			err := m.ResetCfg(context.Background(), tt.name)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Errorf("ResetCfg() unexpected error: %s", s)
			}
		})
	}
}

func TestGenerateSelfSigned(t *testing.T) {
	m := &Manager{
		nodes: map[string]node.Node{
			"certable": &certable{
				proto: &tpb.Node{
					Config: &tpb.Config{
						Cert: &tpb.CertificateCfg{
							Config: &tpb.CertificateCfg_SelfSigned{},
						},
					},
				},
			},
			"certable_err": &certable{
				gErr: "failed to generate certs",
				proto: &tpb.Node{
					Config: &tpb.Config{
						Cert: &tpb.CertificateCfg{
							Config: &tpb.CertificateCfg_SelfSigned{},
						},
					},
				},
			},
			"not_certable": &notCertable{
				proto: &tpb.Node{
					Config: &tpb.Config{
						Cert: &tpb.CertificateCfg{
							Config: &tpb.CertificateCfg_SelfSigned{},
						},
					},
				},
			},
			"no_info": &certable{},
		},
	}
	tests := []struct {
		desc    string
		name    string
		wantErr string
	}{{
		desc: "certable",
		name: "certable",
	}, {
		desc:    "certable failure",
		name:    "certable_err",
		wantErr: "failed to generate certs",
	}, {
		desc:    "not certable",
		name:    "not_certable",
		wantErr: "does not implement Certer interface",
	}, {
		desc: "no cert info",
		name: "no_info",
	}, {
		desc:    "node not found",
		name:    "nonexistent",
		wantErr: "not found",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			err := m.GenerateSelfSigned(context.Background(), tt.name)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Errorf("GenerateSelfSigned() unexpected error: %s", s)
			}
		})
	}
}

func TestStateMap(t *testing.T) {
	type nodeInfo struct {
		name  string
		phase node.Status
	}

	tests := []struct {
		desc  string
		nodes []*nodeInfo
		want  cpb.TopologyState
	}{{
		desc: "no nodes",
		want: cpb.TopologyState_TOPOLOGY_STATE_UNSPECIFIED,
	}, {
		desc: "one node failed",
		nodes: []*nodeInfo{
			{"n1", node.StatusFailed},
			{"n2", node.StatusRunning},
			{"n3", node.StatusRunning},
		},
		want: cpb.TopologyState_TOPOLOGY_STATE_ERROR,
	}, {
		desc: "one node failed with one node pending",
		nodes: []*nodeInfo{
			{"n1", node.StatusFailed},
			{"n2", node.StatusRunning},
			{"n3", node.StatusRunning},
		},
		want: cpb.TopologyState_TOPOLOGY_STATE_ERROR,
	}, {
		desc: "one node failed, one node pending, one node unknown",
		nodes: []*nodeInfo{
			{"n1", node.StatusFailed},
			{"n2", node.StatusPending},
			{"n3", node.StatusUnknown},
		},
		want: cpb.TopologyState_TOPOLOGY_STATE_ERROR,
	}, {
		desc: "all nodes failed",
		nodes: []*nodeInfo{
			{"n1", node.StatusFailed},
			{"n2", node.StatusFailed},
			{"n3", node.StatusFailed},
		},
		want: cpb.TopologyState_TOPOLOGY_STATE_ERROR,
	}, {
		desc: "one node pending",
		nodes: []*nodeInfo{
			{"n1", node.StatusPending},
			{"n2", node.StatusRunning},
			{"n3", node.StatusRunning},
		},
		want: cpb.TopologyState_TOPOLOGY_STATE_CREATING,
	},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			sm := &stateMap{}
			for _, n := range tt.nodes {
				sm.setNodeState(n.name, n.phase)
			}
			got := sm.topologyState()
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestUpdateServicePortName(t *testing.T) {
	tests := []struct {
		desc string
		key  uint32
		svc  *tpb.Service
		want *tpb.Service
	}{
		{
			desc: "services valid names with duplicates",
			svc: &tpb.Service{
				Name:   "gnmi",
				Names:  []string{"gnmi", "gribi", "gribi"},
				Inside: 9339,
			},
			want: &tpb.Service{
				Name:   "gnmi",
				Names:  []string{"gnmi", "gribi", "gribi"},
				Inside: 9339,
			},
		},
		{
			desc: "services valid names with empty name",
			svc: &tpb.Service{
				Names:  []string{"gnmi", "gribi"},
				Inside: 9339,
			},
			want: &tpb.Service{
				Name:   "gnmi",
				Names:  []string{"gnmi", "gribi"},
				Inside: 9339,
			},
		},
		{
			desc: "services valid names with empty string",
			svc: &tpb.Service{
				Name:   "gnmi",
				Names:  []string{"", "gribi"},
				Inside: 9339,
			},
			want: &tpb.Service{
				Name:   "gnmi",
				Names:  []string{"gribi"},
				Inside: 9339,
			},
		},
		{
			desc: "services empty name and names",
			svc: &tpb.Service{
				Inside: 9339,
			},
			key: uint32(1000),
			want: &tpb.Service{
				Name:   "port-1000",
				Inside: 9339,
			},
		},
		{
			desc: "services valid name with empty names",
			svc: &tpb.Service{
				Name:   "gnmi",
				Inside: 9339,
			},
			key: uint32(1000),
			want: &tpb.Service{
				Name:   "gnmi",
				Inside: 9339,
			},
		},
	}

	for _, tt := range tests {
		updateServicePortName(tt.svc, tt.key)
		if s := cmp.Diff(tt.svc, tt.want, protocmp.Transform()); s != "" {
			t.Fatalf("updateServicePortName() failed: %s \n\n got: %s", s, tt.svc)
		}
	}
}

func TestOptions(t *testing.T) {
	m := &Manager{}
	WithKubecfg("kubeconfig")(m)
	if m.kubecfg != "kubeconfig" {
		t.Errorf("WithKubecfg failed, got %q", m.kubecfg)
	}

	WithBasePath("/base/path")(m)
	if m.basePath != "/base/path" {
		t.Errorf("WithBasePath failed, got %q", m.basePath)
	}

	WithProgress(true)(m)
	if !m.progress {
		t.Errorf("WithProgress failed, got %v", m.progress)
	}

	WithSkipDeleteWait(true)(m)
	if !m.skipDeleteWait {
		t.Errorf("WithSkipDeleteWait failed, got %v", m.skipDeleteWait)
	}
}

func TestWatch(t *testing.T) {
	tf := dfake.NewSimpleDynamicClient(topologyv1.Scheme, &topologyv1.Topology{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
	})
	m := &Manager{
		dClient: tf,
		topo: &tpb.Topology{
			Name: "test",
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := m.Watch(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Watch() unexpected error: %v", err)
	}
}

func TestIsNodeReady(t *testing.T) {
	tests := []struct {
		desc string
		node *corev1.Node
		want bool
	}{
		{
			desc: "ready node with no taints",
			node: &corev1.Node{
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
					},
				},
			},
			want: true,
		},
		{
			desc: "unready node condition false",
			node: &corev1.Node{
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
					},
				},
			},
			want: false,
		},
		{
			desc: "no ready condition",
			node: &corev1.Node{
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
					},
				},
			},
			want: false,
		},
		{
			desc: "ready node with not-ready taint",
			node: &corev1.Node{
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoSchedule},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
					},
				},
			},
			want: false,
		},
		{
			desc: "ready node with network-unavailable taint",
			node: &corev1.Node{
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: corev1.TaintNodeNetworkUnavailable, Effect: corev1.TaintEffectNoSchedule},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
					},
				},
			},
			want: false,
		},
		{
			desc: "ready node with control-plane taint",
			node: &corev1.Node{
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
					},
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if got := isNodeReady(tt.node); got != tt.want {
				t.Errorf("isNodeReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWaitClusterReady(t *testing.T) {
	tests := []struct {
		desc    string
		nodes   []runtime.Object
		timeout time.Duration
		wantErr bool
	}{
		{
			desc:    "empty nodes list",
			nodes:   nil,
			timeout: 100 * time.Millisecond,
			wantErr: false,
		},
		{
			desc: "all nodes ready",
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
						},
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-2"},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
						},
					},
				},
			},
			timeout: 100 * time.Millisecond,
			wantErr: false,
		},
		{
			desc: "unready node times out",
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
						},
					},
				},
			},
			timeout: 50 * time.Millisecond,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			kf := kfake.NewSimpleClientset(tt.nodes...)
			m := &Manager{
				kClient: kf,
			}
			ctx, cancel := context.WithTimeout(context.Background(), tt.timeout)
			defer cancel()
			err := m.waitClusterReady(ctx)
			if (err != nil) != tt.wantErr {
				t.Errorf("waitClusterReady() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestPopulateServiceMap(t *testing.T) {
	tests := []struct {
		desc    string
		service *corev1.Service
		inMap   map[uint32]*tpb.Service
		wantMap map[uint32]*tpb.Service
		wantErr string
	}{
		{
			desc:    "nil service",
			service: nil,
			inMap:   map[uint32]*tpb.Service{},
			wantErr: "service and map must not be nil",
		},
		{
			desc: "loadbalancer service missing ingress errors",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "lb-svc"},
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeLoadBalancer,
					Ports: []corev1.ServicePort{{
						Port:       80,
						TargetPort: intstr.FromInt(8080),
					}},
				},
			},
			inMap:   map[uint32]*tpb.Service{},
			wantErr: "service lb-svc has no external loadbalancer configured",
		},
		{
			desc: "loadbalancer service with ingress",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "lb-svc"},
				Spec: corev1.ServiceSpec{
					Type:      corev1.ServiceTypeLoadBalancer,
					ClusterIP: "10.0.0.1",
					Ports: []corev1.ServicePort{{
						Name:       "http",
						Port:       80,
						TargetPort: intstr.FromInt(8080),
					}},
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP: "192.168.1.100",
						}},
					},
				},
			},
			inMap: map[uint32]*tpb.Service{},
			wantMap: map[uint32]*tpb.Service{
				80: {
					Name:      "http",
					Outside:   80,
					Inside:    8080,
					InsideIp:  "10.0.0.1",
					OutsideIp: "192.168.1.100",
					Type:      tpb.Service_LOAD_BALANCER,
				},
			},
		},
		{
			desc: "nodeport service does not require ingress",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "np-svc"},
				Spec: corev1.ServiceSpec{
					Type:      corev1.ServiceTypeNodePort,
					ClusterIP: "10.0.0.2",
					Ports: []corev1.ServicePort{{
						Name:       "ssh",
						Port:       22,
						TargetPort: intstr.FromInt(22),
						NodePort:   30022,
					}},
				},
			},
			inMap: map[uint32]*tpb.Service{},
			wantMap: map[uint32]*tpb.Service{
				22: {
					Name:     "ssh",
					Outside:  22,
					Inside:   22,
					NodePort: 30022,
					InsideIp: "10.0.0.2",
					Type:     tpb.Service_NODE_PORT,
				},
			},
		},
		{
			desc: "clusterip service does not require ingress",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "cip-svc"},
				Spec: corev1.ServiceSpec{
					Type:      corev1.ServiceTypeClusterIP,
					ClusterIP: "10.0.0.3",
					Ports: []corev1.ServicePort{{
						Name:       "dns",
						Port:       53,
						TargetPort: intstr.FromInt(53),
					}},
				},
			},
			inMap: map[uint32]*tpb.Service{},
			wantMap: map[uint32]*tpb.Service{
				53: {
					Name:     "dns",
					Outside:  53,
					Inside:   53,
					InsideIp: "10.0.0.3",
					Type:     tpb.Service_CLUSTER_IP,
				},
			},
		},
		{
			desc: "empty spec.type defaults to ClusterIP semantics",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "untyped-svc"},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.0.0.4",
					Ports: []corev1.ServicePort{{
						Name:       "app",
						Port:       8080,
						TargetPort: intstr.FromInt(8080),
					}},
				},
			},
			inMap: map[uint32]*tpb.Service{},
			wantMap: map[uint32]*tpb.Service{
				8080: {
					Name:     "app",
					Outside:  8080,
					Inside:   8080,
					InsideIp: "10.0.0.4",
					Type:     tpb.Service_CLUSTER_IP,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			err := populateServiceMap(tt.service, tt.inMap)
			if s := errdiff.Check(err, tt.wantErr); s != "" {
				t.Fatalf("populateServiceMap() error diff: %s", s)
			}
			if tt.wantErr != "" {
				return
			}
			if diff := cmp.Diff(tt.wantMap, tt.inMap, protocmp.Transform()); diff != "" {
				t.Errorf("populateServiceMap() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
