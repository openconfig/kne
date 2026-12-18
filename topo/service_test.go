package topo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tpb "github.com/openconfig/kne/proto/topo"
	"github.com/openconfig/kne/topo/node"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kfake "k8s.io/client-go/kubernetes/fake"
	ktest "k8s.io/client-go/testing"
)

func TestIsServiceReady(t *testing.T) {
	tests := []struct {
		desc string
		svc  *corev1.Service
		want bool
	}{
		{
			desc: "nil service",
			svc:  nil,
			want: false,
		},
		{
			desc: "unspecified service type defaults to ClusterIP",
			svc:  &corev1.Service{},
			want: true,
		},
		{
			desc: "ClusterIP service",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeClusterIP,
				},
			},
			want: true,
		},
		{
			desc: "NodePort service",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeNodePort,
				},
			},
			want: true,
		},
		{
			desc: "LoadBalancer service with no ingress",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeLoadBalancer,
				},
			},
			want: false,
		},
		{
			desc: "LoadBalancer service with empty ingress",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeLoadBalancer,
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{}},
					},
				},
			},
			want: false,
		},
		{
			desc: "LoadBalancer service with ingress IP",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeLoadBalancer,
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{IP: "1.2.3.4"}},
					},
				},
			},
			want: true,
		},
		{
			desc: "LoadBalancer service with ingress hostname",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeLoadBalancer,
				},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{Hostname: "lb.example.com"}},
					},
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			got := isServiceReady(tt.svc)
			if got != tt.want {
				t.Errorf("isServiceReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCalculateServiceTimeout(t *testing.T) {
	tests := []struct {
		desc    string
		timeout time.Duration
		elapsed time.Duration
		want    time.Duration
	}{
		{
			desc:    "timeout 0 returns 0 for stall-bounded polling",
			timeout: 0,
			elapsed: 0,
			want:    0,
		},
		{
			desc:    "timeout 0 with elapsed returns 0 for stall-bounded polling",
			timeout: 0,
			elapsed: 10 * time.Second,
			want:    0,
		},
		{
			desc:    "timeout > minServiceTimeout with plenty of remaining time",
			timeout: 5 * time.Minute,
			elapsed: 1 * time.Minute,
			want:    4 * time.Minute,
		},
		{
			desc:    "timeout > minServiceTimeout but elapsed near timeout uses minServiceTimeout floor",
			timeout: 5 * time.Minute,
			elapsed: 4*time.Minute + 50*time.Second,
			want:    30 * time.Second,
		},
		{
			desc:    "timeout > minServiceTimeout and elapsed >= timeout uses minServiceTimeout floor",
			timeout: 5 * time.Minute,
			elapsed: 5*time.Minute + 10*time.Second,
			want:    30 * time.Second,
		},
		{
			desc:    "timeout < minServiceTimeout uses timeout as floor",
			timeout: time.Second,
			elapsed: 100 * time.Millisecond,
			want:    time.Second,
		},
		{
			desc:    "timeout < minServiceTimeout and elapsed >= timeout uses timeout as floor",
			timeout: time.Second,
			elapsed: 2 * time.Second,
			want:    time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			got := calculateServiceTimeout(tt.timeout, tt.elapsed)
			if got != tt.want {
				t.Errorf("calculateServiceTimeout(%v, %v) = %v, want %v", tt.timeout, tt.elapsed, got, tt.want)
			}
		})
	}
}

func newTestStandardNode(ns, name string, kf *kfake.Clientset) *node.Impl {
	return &node.Impl{
		Namespace:  ns,
		KubeClient: kf,
		Proto: &tpb.Node{
			Name: name,
			Services: map[uint32]*tpb.Service{
				22: {Name: "ssh", Inside: 22},
			},
		},
	}
}

func newTestLBService(ns, name, podLabel, ingressIP string) *corev1.Service {
	var labels map[string]string
	if podLabel != "" {
		labels = map[string]string{"pod": podLabel}
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer,
		},
	}
	if ingressIP != "" {
		svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ingressIP}}
	}
	return svc
}

type serviceSpy struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, call int) ([]*corev1.Service, error)
}

func (s *serviceSpy) call(ctx context.Context) ([]*corev1.Service, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	fn := s.fn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, call)
	}
	return nil, nil
}

func (s *serviceSpy) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type optOutMatcherNode struct {
	*node.Impl
	spy serviceSpy
}

func (*optOutMatcherNode) MatchServices(*node.ServiceIndex) ([]*corev1.Service, bool) {
	return nil, false
}

func (n *optOutMatcherNode) Services(ctx context.Context) ([]*corev1.Service, error) {
	return n.spy.call(ctx)
}

// nonMatcherNode implements node.Node without implementing node.ServiceMatcher
// because embedding the node.Node interface promotes only node.Node methods.
type nonMatcherNode struct {
	node.Node
	spy serviceSpy
}

func (n *nonMatcherNode) Services(ctx context.Context) ([]*corev1.Service, error) {
	return n.spy.call(ctx)
}

func TestCheckServiceStatusBatchedList(t *testing.T) {
	t.Parallel()

	const (
		ns        = "batch-ns"
		nodeCount = 50
	)
	kf := kfake.NewSimpleClientset()
	nodes := make(map[string]node.Node, nodeCount)
	svcs := make([]corev1.Service, 0, nodeCount)
	for i := range nodeCount {
		name := fmt.Sprintf("n%02d", i)
		nodes[name] = newTestStandardNode(ns, name, kf)
		svcs = append(svcs, *newTestLBService(ns, "service-"+name, name, ""))
	}

	var mu sync.Mutex
	poll := 0
	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		mu.Lock()
		poll++
		curPoll := poll
		items := make([]corev1.Service, len(svcs))
		for i := range svcs {
			items[i] = *svcs[i].DeepCopy()
			if curPoll >= 2 {
				items[i].Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: fmt.Sprintf("10.0.0.%d", i+1)}}
			}
		}
		mu.Unlock()
		return true, &corev1.ServiceList{Items: items}, nil
	})

	m := &Manager{
		topo:                &tpb.Topology{Name: ns},
		nodes:               nodes,
		kClient:             kf,
		serviceStallTimeout: time.Second,
		servicePollInterval: time.Millisecond,
	}

	if err := m.checkServiceStatus(t.Context(), 0); err != nil {
		t.Fatalf("checkServiceStatus(ctx, 0) with %d standard nodes failed: %v", nodeCount, err)
	}

	var listActions, getActions int
	for _, act := range kf.Actions() {
		if act.GetResource().Resource != "services" {
			continue
		}
		switch act.GetVerb() {
		case "list":
			listActions++
		case "get":
			getActions++
		}
	}
	if listActions != 2 {
		t.Errorf("checkServiceStatus(ctx, 0) issued %d service list actions across 2 polls for %d nodes, want 2", listActions, nodeCount)
	}
	if getActions != 0 {
		t.Errorf("checkServiceStatus(ctx, 0) issued %d service get actions, want 0", getActions)
	}
}

func TestCheckServiceStatusMixedFallback(t *testing.T) {
	t.Parallel()

	const ns = "mixed-ns"
	kf := kfake.NewSimpleClientset(
		newTestLBService(ns, "service-std-pod", "std-pod", "10.0.0.1"),
		newTestLBService(ns, "service-std-op", "", "10.0.0.2"),
	)

	optOut := &optOutMatcherNode{
		Impl: newTestStandardNode(ns, "custom-optout", kf),
		spy: serviceSpy{
			fn: func(_ context.Context, call int) ([]*corev1.Service, error) {
				if call == 1 {
					return []*corev1.Service{newTestLBService(ns, "ixia-svc", "", "")}, nil
				}
				return []*corev1.Service{newTestLBService(ns, "ixia-svc", "", "10.0.0.3")}, nil
			},
		},
	}
	nonMatcher := &nonMatcherNode{
		Node: newTestStandardNode(ns, "custom-nonmatcher", kf),
		spy: serviceSpy{
			fn: func(_ context.Context, call int) ([]*corev1.Service, error) {
				if call == 1 {
					return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "services"}, "custom-nonmatcher")
				}
				return []*corev1.Service{newTestLBService(ns, "custom-svc", "", "10.0.0.4")}, nil
			},
		},
	}
	if _, ok := node.Node(nonMatcher).(node.ServiceMatcher); ok {
		t.Fatalf("nonMatcherNode unexpectedly implements node.ServiceMatcher")
	}

	m := &Manager{
		topo: &tpb.Topology{Name: ns},
		nodes: map[string]node.Node{
			"std-pod":           newTestStandardNode(ns, "std-pod", kf),
			"std-op":            newTestStandardNode(ns, "std-op", kf),
			"custom-optout":     optOut,
			"custom-nonmatcher": nonMatcher,
		},
		kClient:             kf,
		serviceStallTimeout: time.Second,
		servicePollInterval: time.Millisecond,
	}

	if err := m.checkServiceStatus(t.Context(), 0); err != nil {
		t.Fatalf("checkServiceStatus(ctx, 0) mixed nodes failed: %v", err)
	}

	if got := optOut.spy.count(); got != 2 {
		t.Errorf("optOutMatcherNode.Services() calls = %d, want 2", got)
	}
	if got := nonMatcher.spy.count(); got != 2 {
		t.Errorf("nonMatcherNode.Services() calls = %d, want 2", got)
	}

	var listActions, selectorLists, getActions int
	for _, act := range kf.Actions() {
		if act.GetResource().Resource != "services" {
			continue
		}
		switch act.GetVerb() {
		case "list":
			listActions++
			if la, ok := act.(ktest.ListAction); ok && !la.GetListRestrictions().Labels.Empty() {
				selectorLists++
			}
		case "get":
			getActions++
		}
	}
	// Poll 1 lists once while ServiceMatcher nodes are pending and moves
	// optOutMatcherNode to fallbacks; poll 2 has only fallback nodes remaining,
	// so no second namespace-wide list is issued.
	if listActions != 1 {
		t.Errorf("checkServiceStatus(ctx, 0) service list actions = %d, want 1", listActions)
	}
	if selectorLists != 0 {
		t.Errorf("checkServiceStatus(ctx, 0) per-node label-selector list actions = %d, want 0", selectorLists)
	}
	if getActions != 0 {
		t.Errorf("checkServiceStatus(ctx, 0) per-node service get actions = %d, want 0", getActions)
	}
}

func TestCheckServiceStatusFallbackOnlySkipsList(t *testing.T) {
	t.Parallel()

	const ns = "fallback-only-ns"
	kf := kfake.NewSimpleClientset()
	noSvcNode := &node.Impl{
		Namespace:  ns,
		KubeClient: kf,
		Proto:      &tpb.Node{Name: "nosvc"},
	}
	nonMatcher := &nonMatcherNode{
		Node: newTestStandardNode(ns, "custom", kf),
		spy: serviceSpy{
			fn: func(_ context.Context, _ int) ([]*corev1.Service, error) {
				return []*corev1.Service{newTestLBService(ns, "custom-svc", "", "10.0.0.1")}, nil
			},
		},
	}

	m := &Manager{
		topo: &tpb.Topology{Name: ns},
		nodes: map[string]node.Node{
			"nosvc":  noSvcNode,
			"custom": nonMatcher,
		},
		kClient:             kf,
		serviceStallTimeout: time.Second,
		servicePollInterval: time.Millisecond,
	}

	if err := m.checkServiceStatus(t.Context(), 0); err != nil {
		t.Fatalf("checkServiceStatus(ctx, 0) fallback-only failed: %v", err)
	}
	if got := len(kf.Actions()); got != 0 {
		t.Errorf("checkServiceStatus(ctx, 0) kClient actions = %d, want 0", got)
	}
	if got := nonMatcher.spy.count(); got != 1 {
		t.Errorf("nonMatcherNode.Services() calls = %d, want 1", got)
	}
}

func TestCheckServiceStatusNilKubeClientFallback(t *testing.T) {
	t.Parallel()

	const ns = "nil-kclient-ns"
	custom := &optOutMatcherNode{
		Impl: newTestStandardNode(ns, "custom", nil),
		spy: serviceSpy{
			fn: func(_ context.Context, _ int) ([]*corev1.Service, error) {
				return []*corev1.Service{newTestLBService(ns, "custom-svc", "", "10.0.0.1")}, nil
			},
		},
	}

	m := &Manager{
		topo:                &tpb.Topology{Name: ns},
		nodes:               map[string]node.Node{"custom": custom},
		serviceStallTimeout: time.Second,
		servicePollInterval: time.Millisecond,
	}

	if err := m.checkServiceStatus(t.Context(), 0); err != nil {
		t.Fatalf("checkServiceStatus(ctx, 0) with nil kClient failed: %v", err)
	}
	if got := custom.spy.count(); got != 1 {
		t.Errorf("optOutMatcherNode.Services() calls with nil kClient = %d, want 1", got)
	}
}

func TestCheckServiceStatusProgressResetsStallWindow(t *testing.T) {
	t.Parallel()

	const (
		ns        = "progress-ns"
		nodeCount = 5
	)
	kf := kfake.NewSimpleClientset()
	nodes := make(map[string]node.Node, nodeCount)
	for i := range nodeCount {
		name := fmt.Sprintf("n%d", i)
		nodes[name] = newTestStandardNode(ns, name, kf)
	}

	var mu sync.Mutex
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	curTime := baseTime
	listCalls := 0

	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		mu.Lock()
		listCalls++
		curTime = curTime.Add(35 * time.Millisecond)
		// Poll 1 makes no progress; polls 2..6 assign IPs to n0..n4 one per poll
		// so total simulated time reaches 210ms (> 100ms stall window) with every
		// inter-progress gap staying below 100ms.
		readyCount := listCalls - 1
		mu.Unlock()

		items := make([]corev1.Service, 0, nodeCount)
		for i := range nodeCount {
			name := fmt.Sprintf("n%d", i)
			ip := ""
			if i < readyCount {
				ip = fmt.Sprintf("10.0.1.%d", i+1)
			}
			items = append(items, *newTestLBService(ns, "service-"+name, name, ip))
		}
		return true, &corev1.ServiceList{Items: items}, nil
	})

	m := &Manager{
		topo:                &tpb.Topology{Name: ns},
		nodes:               nodes,
		kClient:             kf,
		serviceStallTimeout: 100 * time.Millisecond,
		servicePollInterval: 5 * time.Millisecond,
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		},
	}

	if err := m.checkServiceStatus(t.Context(), 0); err != nil {
		t.Fatalf("checkServiceStatus(ctx, 0) staggered progress failed: %v", err)
	}

	mu.Lock()
	gotCalls := listCalls
	elapsed := curTime.Sub(baseTime)
	mu.Unlock()
	if gotCalls != nodeCount+1 {
		t.Errorf("checkServiceStatus(ctx, 0) list calls = %d, want %d (all %d nodes ready)", gotCalls, nodeCount+1, nodeCount)
	}
	if elapsed <= m.serviceStallTimeout {
		t.Errorf("simulated elapsed time = %v, want > stall timeout %v", elapsed, m.serviceStallTimeout)
	}
}

func TestCheckServiceStatusZeroProgressStallExit(t *testing.T) {
	t.Parallel()

	const ns = "stall-ns"
	kf := kfake.NewSimpleClientset()

	var mu sync.Mutex
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	curTime := baseTime
	listCalls := 0
	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		mu.Lock()
		listCalls++
		curTime = curTime.Add(10 * time.Millisecond)
		mu.Unlock()
		return true, &corev1.ServiceList{
			Items: []corev1.Service{
				*newTestLBService(ns, "service-ready", "ready", "10.0.2.1"),
				*newTestLBService(ns, "service-pending", "pending", ""),
			},
		}, nil
	})

	m := &Manager{
		topo: &tpb.Topology{Name: ns},
		nodes: map[string]node.Node{
			"ready":   newTestStandardNode(ns, "ready", kf),
			"pending": newTestStandardNode(ns, "pending", kf),
		},
		kClient:             kf,
		serviceStallTimeout: 50 * time.Millisecond,
		servicePollInterval: time.Millisecond,
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		},
	}

	if err := m.checkServiceStatus(t.Context(), 0); err != nil {
		t.Fatalf("checkServiceStatus(ctx, 0) on stalled service returned error %v, want nil", err)
	}

	// Poll 1 (t=10ms) marks "ready" complete (resetting lastProgress to 10ms);
	// polls 2..6 (t=20ms..60ms) make no progress and exit once t-lastProgress >= 50ms.
	mu.Lock()
	gotCalls := listCalls
	elapsed := curTime.Sub(baseTime)
	mu.Unlock()
	if gotCalls != 6 {
		t.Errorf("checkServiceStatus(ctx, 0) list calls = %d, want 6", gotCalls)
	}
	if elapsed != 60*time.Millisecond {
		t.Errorf("checkServiceStatus(ctx, 0) simulated elapsed = %v, want 60ms", elapsed)
	}
}

func TestCheckServiceStatusExplicitTimeoutWallClock(t *testing.T) {
	t.Parallel()

	const (
		ns        = "explicit-timeout-ns"
		nodeCount = 3
	)
	kf := kfake.NewSimpleClientset()
	nodes := make(map[string]node.Node, nodeCount)
	for i := range nodeCount {
		name := fmt.Sprintf("n%d", i)
		nodes[name] = newTestStandardNode(ns, name, kf)
	}

	var mu sync.Mutex
	curTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	listCalls := 0
	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		mu.Lock()
		listCalls++
		curTime = curTime.Add(40 * time.Millisecond)
		readyCount := listCalls
		mu.Unlock()

		// Even though nodes become ready one per poll (resetting any stall
		// window), the explicit 100ms wall-clock timeout must stop on poll 3
		// (120ms elapsed) while n2 is still pending.
		items := make([]corev1.Service, 0, nodeCount)
		for i := range nodeCount {
			name := fmt.Sprintf("n%d", i)
			ip := ""
			if i < readyCount && i < nodeCount-1 {
				ip = fmt.Sprintf("10.0.3.%d", i+1)
			}
			items = append(items, *newTestLBService(ns, "service-"+name, name, ip))
		}
		return true, &corev1.ServiceList{Items: items}, nil
	})

	m := &Manager{
		topo:                &tpb.Topology{Name: ns},
		nodes:               nodes,
		kClient:             kf,
		serviceStallTimeout: time.Hour,
		servicePollInterval: 5 * time.Millisecond,
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		},
	}

	if err := m.checkServiceStatus(t.Context(), 100*time.Millisecond); err != nil {
		t.Fatalf("checkServiceStatus(ctx, 100ms) returned error %v, want nil", err)
	}
	mu.Lock()
	gotCalls := listCalls
	mu.Unlock()
	if gotCalls != 3 {
		t.Errorf("checkServiceStatus(ctx, 100ms) list calls = %d, want 3", gotCalls)
	}
}

func TestCheckServiceStatusCanceledMidProgress(t *testing.T) {
	t.Parallel()

	const ns = "cancel-mid-ns"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	kf := kfake.NewSimpleClientset()
	var mu sync.Mutex
	listCalls := 0
	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		mu.Lock()
		listCalls++
		call := listCalls
		mu.Unlock()
		if call == 2 {
			cancel()
		}
		return true, &corev1.ServiceList{
			Items: []corev1.Service{
				*newTestLBService(ns, "service-n0", "n0", "10.0.4.1"),
				*newTestLBService(ns, "service-n1", "n1", ""),
			},
		}, nil
	})

	m := &Manager{
		topo: &tpb.Topology{Name: ns},
		nodes: map[string]node.Node{
			"n0": newTestStandardNode(ns, "n0", kf),
			"n1": newTestStandardNode(ns, "n1", kf),
		},
		kClient:             kf,
		serviceStallTimeout: time.Hour,
		servicePollInterval: time.Millisecond,
	}

	err := m.checkServiceStatus(ctx, 0)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("checkServiceStatus(canceledCtx, 0) error = %v, want %v", err, context.Canceled)
	}
	mu.Lock()
	gotCalls := listCalls
	mu.Unlock()
	if gotCalls != 2 {
		t.Errorf("checkServiceStatus(canceledCtx, 0) list calls = %d, want 2", gotCalls)
	}
}

func TestCheckServiceStatusCanceledBeatsTimeout(t *testing.T) {
	t.Parallel()

	const ns = "cancel-vs-timeout-ns"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var mu sync.Mutex
	curTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	kf := kfake.NewSimpleClientset()
	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		// Both cancel ctx and expire the stall timeout on the same poll;
		// context cancellation must take precedence over a benign timeout exit.
		mu.Lock()
		curTime = curTime.Add(time.Minute)
		mu.Unlock()
		cancel()
		return true, &corev1.ServiceList{
			Items: []corev1.Service{*newTestLBService(ns, "service-n0", "n0", "")},
		}, nil
	})

	m := &Manager{
		topo:                &tpb.Topology{Name: ns},
		nodes:               map[string]node.Node{"n0": newTestStandardNode(ns, "n0", kf)},
		kClient:             kf,
		serviceStallTimeout: 10 * time.Millisecond,
		servicePollInterval: time.Millisecond,
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		},
	}

	err := m.checkServiceStatus(ctx, 0)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("checkServiceStatus(canceledCtx, 0) when timeout also expired error = %v, want %v", err, context.Canceled)
	}
}

func TestCheckServiceStatusCanceledWhileWaiting(t *testing.T) {
	t.Parallel()

	const ns = "cancel-wait-ns"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	kf := kfake.NewSimpleClientset(
		newTestLBService(ns, "service-n0", "n0", ""),
	)
	polled := make(chan struct{})
	var once sync.Once
	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		once.Do(func() { close(polled) })
		return false, nil, nil
	})

	m := &Manager{
		topo: &tpb.Topology{Name: ns},
		nodes: map[string]node.Node{
			"n0": newTestStandardNode(ns, "n0", kf),
		},
		kClient:             kf,
		serviceStallTimeout: time.Hour,
		servicePollInterval: time.Hour,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- m.checkServiceStatus(ctx, 0)
	}()

	<-polled
	cancel()

	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Errorf("checkServiceStatus(canceledCtx, 0) while waiting error = %v, want %v", err, context.Canceled)
	}
}

func TestCheckServiceStatusListError(t *testing.T) {
	t.Parallel()

	const ns = "list-err-ns"
	wantErr := errors.New("apiserver unavailable")
	kf := kfake.NewSimpleClientset()
	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		return true, nil, wantErr
	})

	m := &Manager{
		topo: &tpb.Topology{Name: ns},
		nodes: map[string]node.Node{
			"n0": newTestStandardNode(ns, "n0", kf),
		},
		kClient:             kf,
		serviceStallTimeout: time.Second,
		servicePollInterval: time.Millisecond,
	}

	err := m.checkServiceStatus(t.Context(), 0)
	if !errors.Is(err, wantErr) {
		t.Errorf("checkServiceStatus(ctx, 0) error = %v, want %v", err, wantErr)
	}
	if got := len(kf.Actions()); got != 1 {
		t.Errorf("checkServiceStatus(ctx, 0) list attempts on error = %d, want 1", got)
	}
}

func TestCheckServiceStatusFallbackError(t *testing.T) {
	t.Parallel()

	const ns = "fallback-err-ns"
	wantErr := errors.New("crd lookup failed")
	kf := kfake.NewSimpleClientset()
	custom := &nonMatcherNode{
		Node: newTestStandardNode(ns, "custom", kf),
		spy: serviceSpy{
			fn: func(_ context.Context, _ int) ([]*corev1.Service, error) {
				return nil, wantErr
			},
		},
	}

	m := &Manager{
		topo: &tpb.Topology{Name: ns},
		nodes: map[string]node.Node{
			"custom": custom,
		},
		kClient:             kf,
		serviceStallTimeout: time.Second,
		servicePollInterval: time.Millisecond,
	}

	err := m.checkServiceStatus(t.Context(), 0)
	if !errors.Is(err, wantErr) {
		t.Errorf("checkServiceStatus(ctx, 0) fallback error = %v, want %v", err, wantErr)
	}
}

func TestFormatPendingNodes(t *testing.T) {
	t.Parallel()

	many := make([]string, maxLoggedPendingNodes+5)
	for i := range many {
		many[i] = fmt.Sprintf("n%02d", i)
	}

	tests := []struct {
		name  string
		names []string
		want  string
	}{
		{
			name:  "single_node",
			names: []string{"r1"},
			want:  "r1",
		},
		{
			name:  "at_cap_not_truncated",
			names: many[:maxLoggedPendingNodes],
			want:  strings.Join(many[:maxLoggedPendingNodes], ", "),
		},
		{
			name:  "over_cap_truncated",
			names: many,
			want:  strings.Join(many[:maxLoggedPendingNodes], ", ") + " ... (+5 more)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := formatPendingNodes(tc.names); got != tc.want {
				t.Errorf("formatPendingNodes(%d names) = %q, want %q", len(tc.names), got, tc.want)
			}
		})
	}
}

func TestCheckServiceStatusCanceledReportsPendingNodes(t *testing.T) {
	t.Parallel()

	const ns = "cancel-pending-names-ns"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	kf := kfake.NewSimpleClientset()
	kf.PrependReactor("list", "services", func(action ktest.Action) (bool, runtime.Object, error) {
		return true, &corev1.ServiceList{
			Items: []corev1.Service{
				*newTestLBService(ns, "service-ready-std", "ready-std", "10.0.5.1"),
				*newTestLBService(ns, "service-pending-std", "pending-std", ""),
			},
		}, nil
	})

	pendingFallback := &nonMatcherNode{
		Node: newTestStandardNode(ns, "pending-custom", kf),
		spy: serviceSpy{
			fn: func(_ context.Context, _ int) ([]*corev1.Service, error) {
				cancel()
				return []*corev1.Service{newTestLBService(ns, "custom-svc", "", "")}, nil
			},
		},
	}

	m := &Manager{
		topo: &tpb.Topology{Name: ns},
		nodes: map[string]node.Node{
			"ready-std":      newTestStandardNode(ns, "ready-std", kf),
			"pending-std":    newTestStandardNode(ns, "pending-std", kf),
			"pending-custom": pendingFallback,
		},
		kClient:             kf,
		serviceStallTimeout: time.Hour,
		servicePollInterval: time.Hour,
	}

	err := m.checkServiceStatus(ctx, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("checkServiceStatus(canceledCtx, 0) error = %v, want %v", err, context.Canceled)
	}
	msg := err.Error()
	for _, wantName := range []string{"pending-custom", "pending-std"} {
		if !strings.Contains(msg, wantName) {
			t.Errorf("checkServiceStatus(canceledCtx, 0) error = %q, want pending node %q included", msg, wantName)
		}
	}
	if strings.Contains(msg, "ready-std") {
		t.Errorf("checkServiceStatus(canceledCtx, 0) error = %q, must not include ready node %q", msg, "ready-std")
	}
}

func TestCheckServiceStatusTimerClampsToRemaining(t *testing.T) {
	t.Parallel()

	const ns = "clamp-timer-ns"
	// Safety deadline ensures the test fails promptly instead of hanging for an
	// hour if the sleep timer is not clamped to remaining.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	kf := kfake.NewSimpleClientset(
		newTestLBService(ns, "service-n0", "n0", ""),
	)

	m := &Manager{
		topo:                &tpb.Topology{Name: ns},
		nodes:               map[string]node.Node{"n0": newTestStandardNode(ns, "n0", kf)},
		kClient:             kf,
		serviceStallTimeout: time.Hour,
		servicePollInterval: time.Hour,
	}

	if err := m.checkServiceStatus(ctx, 20*time.Millisecond); err != nil {
		t.Fatalf("checkServiceStatus(ctx, 20ms) with 1h pollInterval returned error %v, want nil", err)
	}

	var listActions int
	for _, act := range kf.Actions() {
		if act.GetResource().Resource == "services" && act.GetVerb() == "list" {
			listActions++
		}
	}
	if listActions < 2 {
		t.Errorf("checkServiceStatus(ctx, 20ms) list actions = %d, want >= 2", listActions)
	}
}
