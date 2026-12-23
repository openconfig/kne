package keysight

import (
	"testing"

	"github.com/openconfig/gnmi/errdiff"
	tpb "github.com/openconfig/kne/proto/topo"
	"github.com/openconfig/kne/topo/node"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestNew(t *testing.T) {
	tests := []struct {
		desc    string
		nImpl   *node.Impl
		want    *tpb.Node
		wantErr string
	}{{
		desc:    "nil impl",
		wantErr: "nodeImpl cannot be nil",
	}, {
		desc:    "nil pb",
		wantErr: "nodeImpl.Proto cannot be nil",
		nImpl:   &node.Impl{},
	}, {
		desc: "empty pb defaults",
		nImpl: &node.Impl{
			Proto: &tpb.Node{
				Config: &tpb.Config{
					Image: "foo:bar",
				},
			},
		},
		want: &tpb.Node{
			Config: &tpb.Config{
				Image: "foo:bar",
			},
			Services: map[uint32]*tpb.Service{
				8443: {
					Name:   "https",
					Inside: 8443,
				},
				40051: {
					Name:   "grpc",
					Inside: 40051,
				},
				50051: {
					Name:   "gnmi",
					Inside: 50051,
				},
			},
			Labels: map[string]string{
				"ondatra-role": "ATE",
			},
		},
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			n, err := New(tt.nImpl)
			if s := errdiff.Substring(err, tt.wantErr); s != "" {
				t.Fatalf("unexpected error: got %v, want %s", err, s)
			}
			if tt.wantErr != "" {
				return
			}
			if !proto.Equal(n.GetProto(), tt.want) {
				t.Fatalf("New() failed: got\n%swant\n%s", prototext.Format(n.GetProto()), prototext.Format(tt.want))
			}
		})
	}
}

func TestMatchServicesOptOut(t *testing.T) {
	t.Parallel()

	raw, err := New(&node.Impl{
		Namespace: "test",
		Proto:     &tpb.Node{Name: "otg1"},
	})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	n, ok := raw.(*Node)
	if !ok {
		t.Fatalf("New() returned %T, want *keysight.Node", raw)
	}

	idx := node.NewServiceIndex(&corev1.ServiceList{
		Items: []corev1.Service{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "service-otg1-pod",
					Labels: map[string]string{"pod": "otg1"},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "service-otg1",
				},
			},
		},
	})

	var matcher node.ServiceMatcher = n
	svcs, matched := matcher.MatchServices(idx)
	if matched || svcs != nil {
		t.Errorf("(*keysight.Node).MatchServices(idx) = (%v, %v), want (nil, false)", svcs, matched)
	}
}
