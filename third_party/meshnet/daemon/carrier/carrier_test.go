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

func TestConcurrentRunStopDoesNotLeak(t *testing.T) {
	for i := 0; i < 100; i++ {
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
			InitialBackoff: func() time.Duration { return time.Millisecond },
			MaxBackoff:     func() time.Duration { return 5 * time.Millisecond },
		})

		p := reg.NewPusher(Endpoint{
			NetNS:    "/fake/ns",
			PodName:  "r1",
			IntfName: "eth1",
			BuildRequest: func(adminUp, requestSync bool) (*mpb.WireCarrier, string, bool) {
				return &mpb.WireCarrier{LinkUid: 1, TopoNs: "t", PeerAdminUp: adminUp, RequestSync: requestSync}, "10.0.0.2", true
			},
		})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			reg.Run(p, true)
		}()
		go func() {
			defer wg.Done()
			reg.Stop(p)
		}()
		wg.Wait()
		reg.Wait()

		// Wait briefly for async go nw.stop() / go stop() invoked during unregister/register.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			done := watchStarts == watchStops
			mu.Unlock()
			if done {
				break
			}
			time.Sleep(time.Millisecond)
		}

		mu.Lock()
		if watchStarts != watchStops {
			mu.Unlock()
			t.Fatalf("iteration %d: watch leaked: starts=%d stops=%d", i, watchStarts, watchStops)
		}
		mu.Unlock()
	}
}

func TestRunRequestsSyncInFirstPush(t *testing.T) {
	sent := make(chan *mpb.WireCarrier, 8)
	first := make(chan *mpb.WireCarrier, 1)
	reg := NewRegistry(Config{
		Send: func(_ context.Context, _ string, req *mpb.WireCarrier) (bool, error) {
			sent <- req
			return true, nil
		},
		// Report the admin state and wait for its push before returning, so
		// the push happens while Run is still registering the watch.
		Watch: func(_ string, onChange wireutil.AdminStateFunc) (func(), error) {
			onChange("eth1", true)
			select {
			case req := <-sent:
				first <- req
			case <-time.After(5 * time.Second):
			}
			return func() {}, nil
		},
	})
	p := reg.Start(Endpoint{
		NetNS:    "/fake/ns",
		PodName:  "r1",
		IntfName: "eth1",
		BuildRequest: func(adminUp, requestSync bool) (*mpb.WireCarrier, string, bool) {
			return &mpb.WireCarrier{LinkUid: 1, TopoNs: "t", PeerAdminUp: adminUp, RequestSync: requestSync}, "10.0.0.2", true
		},
	}, true)
	defer reg.Wait()
	defer reg.Stop(p)

	select {
	case req := <-first:
		if !req.PeerAdminUp || !req.RequestSync {
			t.Errorf("first push: PeerAdminUp = %t, RequestSync = %t, want true, true", req.PeerAdminUp, req.RequestSync)
		}
	default:
		t.Fatal("timed out waiting for the first push")
	}
}
