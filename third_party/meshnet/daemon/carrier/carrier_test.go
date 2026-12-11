package carrier

import (
	"context"
	"sync"
	"testing"
	"time"

	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"
)

func TestStopBeforeRunDoesNotLeak(t *testing.T) {
	var mu sync.Mutex
	watchStarts := 0
	watchStops := 0

	reg := NewRegistry(Config{
		Send: func(_ context.Context, _ string, _ *mpb.WireCarrier) (bool, error) {
			return true, nil
		},
		Watch: func(_ string, _ wireutil.AdminStateFunc) (func(), error) {
			mu.Lock()
			watchStarts++
			mu.Unlock()
			return func() {
				mu.Lock()
				watchStops++
				mu.Unlock()
			}, nil
		},
		InitialBackoff: func() time.Duration { return 5 * time.Millisecond },
		MaxBackoff:     func() time.Duration { return 20 * time.Millisecond },
	})

	p := reg.NewPusher(Endpoint{
		NetNS:    "/fake/ns",
		PodName:  "r1",
		IntfName: "eth1",
		BuildRequest: func(adminUp, requestSync bool) (*mpb.WireCarrier, string, bool) {
			return &mpb.WireCarrier{LinkUid: 1, TopoNs: "t", PeerAdminUp: adminUp, RequestSync: requestSync}, "10.0.0.2", true
		},
	})

	// Simulate Stop winning the race before Run starts.
	reg.Stop(p)
	reg.Run(p, true)
	reg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if watchStarts != 0 || watchStops != 0 {
		t.Fatalf("expected no watch started after pre-Run Stop, got starts=%d stops=%d", watchStarts, watchStops)
	}
}

func TestStopDuringWatchDoesNotLeak(t *testing.T) {
	watchEntered := make(chan struct{})
	releaseWatch := make(chan struct{})
	watchStopped := make(chan struct{})

	reg := NewRegistry(Config{
		Send: func(_ context.Context, _ string, _ *mpb.WireCarrier) (bool, error) {
			return true, nil
		},
		Watch: func(_ string, _ wireutil.AdminStateFunc) (func(), error) {
			close(watchEntered)
			<-releaseWatch
			return func() { close(watchStopped) }, nil
		},
		InitialBackoff: func() time.Duration { return 5 * time.Millisecond },
		MaxBackoff:     func() time.Duration { return 20 * time.Millisecond },
	})

	p := reg.NewPusher(Endpoint{
		NetNS:    "/fake/ns",
		PodName:  "r1",
		IntfName: "eth1",
		BuildRequest: func(adminUp, requestSync bool) (*mpb.WireCarrier, string, bool) {
			return &mpb.WireCarrier{LinkUid: 1, TopoNs: "t", PeerAdminUp: adminUp, RequestSync: requestSync}, "10.0.0.2", true
		},
	})

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		reg.Run(p, true)
	}()

	<-watchEntered
	reg.Stop(p)
	close(releaseWatch)
	<-runDone
	reg.Wait()

	select {
	case <-watchStopped:
	case <-time.After(2 * time.Second):
		t.Fatal("netns watch leaked after concurrent Stop during Watch")
	}
}
