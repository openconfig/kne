package vxlan

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"
)

type sentCarrier struct {
	peerIP string
	req    *mpb.WireCarrier
}

type fakeCarrierSender struct {
	mu    sync.Mutex
	reply func(peerIP string, req *mpb.WireCarrier) (bool, error)
	ch    chan sentCarrier
}

func newFakeCarrierSender(reply func(peerIP string, req *mpb.WireCarrier) (bool, error)) *fakeCarrierSender {
	if reply == nil {
		reply = func(string, *mpb.WireCarrier) (bool, error) { return true, nil }
	}
	return &fakeCarrierSender{
		reply: reply,
		ch:    make(chan sentCarrier, 32),
	}
}

func (f *fakeCarrierSender) send(_ context.Context, peerIP string, req *mpb.WireCarrier) (bool, error) {
	f.mu.Lock()
	fn := f.reply
	f.mu.Unlock()
	applied, err := fn(peerIP, req)
	f.ch <- sentCarrier{peerIP: peerIP, req: req}
	return applied, err
}

func (f *fakeCarrierSender) setReply(reply func(peerIP string, req *mpb.WireCarrier) (bool, error)) {
	f.mu.Lock()
	f.reply = reply
	f.mu.Unlock()
}

func (f *fakeCarrierSender) next(t *testing.T) sentCarrier {
	t.Helper()
	select {
	case s := <-f.ch:
		return s
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SetWireCarrier")
		return sentCarrier{}
	}
}

func resetCarrierTestState(t *testing.T) {
	t.Helper()
	origSend := sendWireCarrier
	origSet := setHostVethCarrier
	origWatch := watchAdminState
	origInit := carrierInitialBackoff
	origMax := carrierMaxBackoff

	carrierInitialBackoff = 5 * time.Millisecond
	carrierMaxBackoff = 20 * time.Millisecond

	t.Cleanup(func() {
		var stopped []*Link
		activeLinks.mu.Lock()
		for k, l := range activeLinks.links {
			delete(activeLinks.links, k)
			stopped = append(stopped, l)
		}
		activeLinks.mu.Unlock()

		for _, l := range stopped {
			stopCarrier(l)
		}
		carriers.Wait()

		sendWireCarrier = origSend
		setHostVethCarrier = origSet
		watchAdminState = origWatch
		carrierInitialBackoff = origInit
		carrierMaxBackoff = origMax
	})
}

func TestHostIntfNames(t *testing.T) {
	vxh1, vx1 := HostIntfNames("ns1", "r1", 1)
	vxh2, vx2 := HostIntfNames("ns1", "r1", 1)
	if vxh1 != vxh2 || vx1 != vx2 {
		t.Fatalf("HostIntfNames not deterministic: (%s,%s) vs (%s,%s)", vxh1, vx1, vxh2, vx2)
	}
	if len(vxh1) > 15 || len(vx1) > 15 {
		t.Fatalf("HostIntfNames exceed IFNAMSIZ-1: len(%q)=%d len(%q)=%d", vxh1, len(vxh1), vx1, len(vx1))
	}
	vxh3, vx3 := HostIntfNames("ns1", "r1", 2)
	if vxh1 == vxh3 || vx1 == vx3 {
		t.Fatalf("distinct link UIDs collided: (%s,%s) vs (%s,%s)", vxh1, vx1, vxh3, vx3)
	}
}

func TestCarrierPusherSendsAndRetries(t *testing.T) {
	resetCarrierTestState(t)

	var attempts int
	sender := newFakeCarrierSender(func(_ string, _ *mpb.WireCarrier) (bool, error) {
		attempts++
		if attempts == 1 {
			return false, nil
		}
		if attempts == 2 {
			return false, errors.New("transient")
		}
		return true, nil
	})
	sendWireCarrier = sender.send

	var watchCb wireutil.AdminStateFunc
	watchAdminState = func(_ string, onChange wireutil.AdminStateFunc) (func(), error) {
		watchCb = onChange
		return func() {}, nil
	}

	l := &Link{
		TopoNs:       "topo",
		PodName:      "r1",
		NetNS:        "/fake/netns/r1",
		IntfName:     "eth1",
		LinkUID:      42,
		PeerNodeIP:   "10.0.0.2",
		HostVethName: "vxh-deadbeef",
		HostVxName:   "vx-deadbeef",
	}
	registerLink(l, false)

	// Trigger initial admin-up observation.
	watchCb("eth1", true)

	// Expect 3 sends (false, err, true).
	for i := 0; i < 3; i++ {
		got := sender.next(t)
		if got.peerIP != "10.0.0.2" || got.req.WireIfId != 0 || got.req.LinkUid != 42 || got.req.TopoNs != "topo" || !got.req.PeerAdminUp {
			t.Fatalf("attempt %d: unexpected SetWireCarrier: peer=%q req=%+v", i, got.peerIP, got.req)
		}
	}

	// Flip to admin-down.
	watchCb("eth1", false)
	got := sender.next(t)
	if got.req.PeerAdminUp {
		t.Fatalf("expected PeerAdminUp=false, got true")
	}
}

func TestCarrierPusherStopsOnUnimplemented(t *testing.T) {
	resetCarrierTestState(t)

	sender := newFakeCarrierSender(func(_ string, _ *mpb.WireCarrier) (bool, error) {
		return false, status.Error(codes.Unimplemented, "old peer")
	})
	sendWireCarrier = sender.send

	var watchCb wireutil.AdminStateFunc
	watchAdminState = func(_ string, onChange wireutil.AdminStateFunc) (func(), error) {
		watchCb = onChange
		return func() {}, nil
	}

	l := &Link{
		TopoNs:       "topo",
		PodName:      "r1",
		NetNS:        "/fake/netns/r1",
		IntfName:     "eth1",
		LinkUID:      7,
		PeerNodeIP:   "10.0.0.2",
		HostVethName: "vxh-00000007",
	}
	registerLink(l, false)
	watchCb("eth1", true)

	_ = sender.next(t)
	select {
	case <-l.carrierPusher().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("carrierPusher did not exit after codes.Unimplemented")
	}
}

func TestSetWireCarrier(t *testing.T) {
	resetCarrierTestState(t)

	sender := newFakeCarrierSender(nil)
	sendWireCarrier = sender.send

	var watchCb wireutil.AdminStateFunc
	watchAdminState = func(_ string, onChange wireutil.AdminStateFunc) (func(), error) {
		watchCb = onChange
		return func() {}, nil
	}

	var mu sync.Mutex
	var gotVeth string
	var gotUp bool
	setHostVethCarrier = func(hostVethName string, up bool) error {
		mu.Lock()
		gotVeth = hostVethName
		gotUp = up
		mu.Unlock()
		return nil
	}

	// Unknown link returns applied=false, err=nil.
	applied, err := SetWireCarrier(&mpb.WireCarrier{WireIfId: 0, LinkUid: 99, TopoNs: "topo", PeerAdminUp: false})
	if err != nil || applied {
		t.Fatalf("unknown link: got applied=%t err=%v, want false, nil", applied, err)
	}

	l := &Link{
		TopoNs:       "topo",
		PodName:      "r1",
		NetNS:        "/fake/netns/r1",
		IntfName:     "eth1",
		LinkUID:      7,
		PeerNodeIP:   "10.0.0.2",
		HostVethName: "vxh-00000007",
	}
	registerLink(l, false)
	watchCb("eth1", true)
	_ = sender.next(t) // drain initial push

	// Wrong TopoNs returns applied=false, err=nil.
	applied, err = SetWireCarrier(&mpb.WireCarrier{WireIfId: 0, LinkUid: 7, TopoNs: "other-topo", PeerAdminUp: false})
	if err != nil || applied {
		t.Fatalf("wrong TopoNs: got applied=%t err=%v, want false, nil", applied, err)
	}

	// Apply peer admin-down.
	applied, err = SetWireCarrier(&mpb.WireCarrier{WireIfId: 0, LinkUid: 7, TopoNs: "topo", PeerAdminUp: false})
	if err != nil || !applied {
		t.Fatalf("SetWireCarrier(down): got applied=%t err=%v, want true, nil", applied, err)
	}
	mu.Lock()
	if gotVeth != "vxh-00000007" || gotUp {
		t.Fatalf("setHostVethCarrier got (%q, %t), want (%q, false)", gotVeth, gotUp, "vxh-00000007")
	}
	mu.Unlock()

	// RequestSync triggers a push back with RequestSync=false.
	applied, err = SetWireCarrier(&mpb.WireCarrier{WireIfId: 0, LinkUid: 7, TopoNs: "topo", PeerAdminUp: true, RequestSync: true})
	if err != nil || !applied {
		t.Fatalf("SetWireCarrier(request_sync): got applied=%t err=%v, want true, nil", applied, err)
	}
	got := sender.next(t)
	if !got.req.PeerAdminUp || got.req.RequestSync {
		t.Fatalf("sync reply got PeerAdminUp=%t RequestSync=%t, want true, false", got.req.PeerAdminUp, got.req.RequestSync)
	}
}

func TestSharedNSWatch(t *testing.T) {
	resetCarrierTestState(t)

	sendWireCarrier = newFakeCarrierSender(nil).send

	var mu sync.Mutex
	starts := 0
	stops := 0
	watchAdminState = func(_ string, _ wireutil.AdminStateFunc) (func(), error) {
		mu.Lock()
		starts++
		mu.Unlock()
		return func() {
			mu.Lock()
			stops++
			mu.Unlock()
		}, nil
	}

	l1 := &Link{TopoNs: "topo", PodName: "r1", NetNS: "/fake/ns", IntfName: "eth1", LinkUID: 1, PeerNodeIP: "10.0.0.2"}
	l2 := &Link{TopoNs: "topo", PodName: "r1", NetNS: "/fake/ns", IntfName: "eth2", LinkUID: 2, PeerNodeIP: "10.0.0.2"}
	registerLink(l1, false)
	registerLink(l2, false)

	mu.Lock()
	if starts != 1 {
		t.Fatalf("expected 1 watch start for shared netns, got %d", starts)
	}
	mu.Unlock()

	RemoveLink("topo", "r1", 1)
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	if stops != 0 {
		t.Fatalf("watch stopped prematurely with 1 link remaining")
	}
	mu.Unlock()

	RemoveLink("topo", "r1", 2)
	<-l1.carrierPusher().Done()
	<-l2.carrierPusher().Done()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		s := stops
		mu.Unlock()
		if s == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("watch did not stop after last link unregistered")
}
