package wireutil

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

func linkUpdate(msgType uint16, index int32, name string, flags uint32) netlink.LinkUpdate {
	return netlink.LinkUpdate{
		IfInfomsg: nl.IfInfomsg{IfInfomsg: unix.IfInfomsg{Index: index, Flags: flags}},
		Header:    unix.NlMsghdr{Type: msgType},
		Link:      &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Index: int(index)}},
	}
}

type adminChange struct {
	Name    string
	AdminUp bool
}

func TestWatchAdminUpdates(t *testing.T) {
	const (
		up      = unix.IFF_UP
		running = unix.IFF_UP | unix.IFF_LOWER_UP | unix.IFF_RUNNING
	)
	tests := []struct {
		desc    string
		updates []netlink.LinkUpdate
		want    []adminChange
	}{{
		desc: "existing links are reported once",
		updates: []netlink.LinkUpdate{
			linkUpdate(unix.RTM_NEWLINK, 1, "lo", up),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", 0),
		},
		want: []adminChange{{"lo", true}, {"eth1", false}},
	}, {
		desc: "carrier changes are not reported",
		updates: []netlink.LinkUpdate{
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", up),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", running),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", up),
		},
		want: []adminChange{{"eth1", true}},
	}, {
		desc: "admin transitions are reported",
		updates: []netlink.LinkUpdate{
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", running),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", 0),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", 0),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", up),
		},
		want: []adminChange{{"eth1", true}, {"eth1", false}, {"eth1", true}},
	}, {
		desc: "a rename is reported under the new name",
		updates: []netlink.LinkUpdate{
			linkUpdate(unix.RTM_NEWLINK, 2, "tmp0", up),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", up),
		},
		want: []adminChange{{"tmp0", true}, {"eth1", true}},
	}, {
		desc: "a re-created link is reported again",
		updates: []netlink.LinkUpdate{
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", up),
			linkUpdate(unix.RTM_DELLINK, 2, "eth1", up),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", up),
		},
		want: []adminChange{{"eth1", true}, {"eth1", true}},
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			ch := make(chan netlink.LinkUpdate, len(tt.updates))
			for _, u := range tt.updates {
				ch <- u
			}
			close(ch)
			var got []adminChange
			watchAdminUpdates(ch, func(name string, adminUp bool) {
				got = append(got, adminChange{name, adminUp})
			})
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("watchAdminUpdates() changes diff (-want +got):\n%s", diff)
			}
		})
	}
}

// fakeSubscriber stands in for netlink.LinkSubscribeWithOptions. Each call
// takes the next script, sends its updates, and then either ends the
// subscription with err or keeps it open until done is closed.
type fakeSubscriber struct {
	mu      sync.Mutex
	scripts []fakeSubscription
	calls   int
}

type fakeSubscription struct {
	updates []netlink.LinkUpdate
	// blocking sends updates without watching done, as netlink does.
	blocking bool
	err      error // if set, the subscription ends with this error
	failErr  error // if set, subscribing fails with this error
	// start, if set, is waited for before sending anything.
	start chan struct{}
	// closed, if set, is closed once the subscription has ended and the
	// watch has closed done.
	closed chan struct{}
	// exited, if set, is closed when the subscription goroutine returns.
	exited chan struct{}
}

func (f *fakeSubscriber) subscribe(ch chan<- netlink.LinkUpdate, done <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
	f.mu.Lock()
	var s fakeSubscription
	if f.calls < len(f.scripts) {
		s = f.scripts[f.calls]
	}
	f.calls++
	f.mu.Unlock()
	if s.failErr != nil {
		return s.failErr
	}
	go func() {
		if s.exited != nil {
			defer close(s.exited)
		}
		if s.start != nil {
			<-s.start
		}
		for _, u := range s.updates {
			if s.blocking {
				ch <- u
				continue
			}
			select {
			case ch <- u:
			case <-done:
				close(ch)
				return
			}
		}
		if s.err != nil {
			opts.ErrorCallback(s.err)
		} else {
			<-done
		}
		close(ch)
		if s.closed != nil {
			<-done
			close(s.closed)
		}
	}()
	return nil
}

func (f *fakeSubscriber) numCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// testConfig returns a watch config that uses f and short backoffs.
func testConfig(f *fakeSubscriber) watchConfig {
	return watchConfig{
		subscribe:      f.subscribe,
		initialBackoff: time.Millisecond,
		maxBackoff:     10 * time.Millisecond,
	}
}

// selfNetNS is a network namespace path that any process can open.
const selfNetNS = "/proc/self/ns/net"

// waitClosed fails the test if ch is not closed within 5 seconds.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestWatchAdminStateResubscribes(t *testing.T) {
	const up = unix.IFF_UP
	f := &fakeSubscriber{scripts: []fakeSubscription{{
		// The first subscription sees eth1 go down, then overflows.
		updates: []netlink.LinkUpdate{
			linkUpdate(unix.RTM_NEWLINK, 1, "lo", up),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", up),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", 0),
		},
		err: unix.ENOBUFS,
	}, {
		// Subscribing again fails once.
		failErr: unix.EBUSY,
	}, {
		// The listing of the next subscription shows that eth1 came
		// back up while no subscription was reading, and eth2 appeared.
		updates: []netlink.LinkUpdate{
			linkUpdate(unix.RTM_NEWLINK, 1, "lo", up),
			linkUpdate(unix.RTM_NEWLINK, 2, "eth1", up),
			linkUpdate(unix.RTM_NEWLINK, 3, "eth2", 0),
		},
	}}}

	changes := make(chan adminChange, 16)
	cancel, finished, err := watchAdminState(selfNetNS, func(name string, adminUp bool) {
		changes <- adminChange{name, adminUp}
	}, testConfig(f))
	if err != nil {
		t.Fatalf("watchAdminState() failed: %v", err)
	}
	defer cancel()

	want := []adminChange{{"lo", true}, {"eth1", true}, {"eth1", false}, {"eth1", true}, {"eth2", false}}
	var got []adminChange
	for len(got) < len(want) {
		select {
		case c := <-changes:
			got = append(got, c)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for admin changes; got %v, want %v", got, want)
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("watchAdminState() changes diff (-want +got):\n%s", diff)
	}
	cancel()
	waitClosed(t, finished, "the watch to end after cancel()")
	if n := f.numCalls(); n != 3 {
		t.Errorf("watchAdminState() subscribed %d times, want 3", n)
	}
	select {
	case c := <-changes:
		t.Errorf("unexpected admin change after cancel: %+v", c)
	default:
	}
}

func TestWatchAdminStateStopDuringBackoff(t *testing.T) {
	closed := make(chan struct{})
	f := &fakeSubscriber{scripts: []fakeSubscription{{err: unix.ENOBUFS, closed: closed}}}
	cfg := testConfig(f)
	// Far longer than the test waits for stop.
	cfg.initialBackoff, cfg.maxBackoff = time.Minute, time.Minute
	cancel, finished, err := watchAdminState(selfNetNS, func(string, bool) {}, cfg)
	if err != nil {
		t.Fatalf("watchAdminState() failed: %v", err)
	}
	// The subscription ended and the watch closed it, so it is about to
	// wait out the backoff.
	waitClosed(t, closed, "the first subscription to be closed")
	cancel()
	waitClosed(t, finished, "cancel() to interrupt the resubscribe backoff")
	if n := f.numCalls(); n != 1 {
		t.Errorf("watchAdminState() subscribed %d times, want 1", n)
	}
}

func TestWatchAdminStateStopDrainsUpdates(t *testing.T) {
	// More updates than the subscription channel holds, sent the way
	// netlink sends them: blocking, without watching done.
	var updates []netlink.LinkUpdate
	for i := 0; i < 200; i++ {
		updates = append(updates, linkUpdate(unix.RTM_NEWLINK, 2, "eth1", uint32(i%2)*unix.IFF_UP))
	}
	exited := make(chan struct{})
	f := &fakeSubscriber{scripts: []fakeSubscription{{updates: updates, blocking: true, exited: exited}}}
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	cancel, finished, err := watchAdminState(selfNetNS, func(string, bool) {
		// Hold the consumer on the first update so the channel fills.
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}, testConfig(f))
	if err != nil {
		t.Fatalf("watchAdminState() failed: %v", err)
	}
	waitClosed(t, entered, "the first admin change")
	cancel()
	close(release)
	waitClosed(t, finished, "the watch to end after cancel()")
	waitClosed(t, exited, "the subscription goroutine to exit after cancel()")
	// Updates were waiting, but none may be reported after cancel.
	if n := calls.Load(); n != 1 {
		t.Errorf("watchAdminState() called onChange %d times, want 1", n)
	}
}

func TestWatchAdminStateEndsWhenNetNSGone(t *testing.T) {
	nsPath := filepath.Join(t.TempDir(), "netns")
	if err := os.WriteFile(nsPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile() failed: %v", err)
	}
	// Hold the first subscription open until the path is gone, so the
	// watch cannot resubscribe before that.
	start := make(chan struct{})
	f := &fakeSubscriber{scripts: []fakeSubscription{{err: unix.ENOBUFS, start: start}}}
	cancel, finished, err := watchAdminState(nsPath, func(string, bool) {}, testConfig(f))
	if err != nil {
		t.Fatalf("watchAdminState() failed: %v", err)
	}
	defer cancel()
	if err := os.Remove(nsPath); err != nil {
		t.Fatalf("Remove() failed: %v", err)
	}
	close(start)
	// The watch must end on its own, without cancel.
	waitClosed(t, finished, "the watch to end after the netns path was removed")
	if n := f.numCalls(); n != 1 {
		t.Errorf("watchAdminState() subscribed %d times, want 1", n)
	}
}

func TestSubscribeLinksErrors(t *testing.T) {
	tests := []struct {
		desc       string
		err        error
		wantClosed bool
	}{{
		desc:       "an interrupted listing ends the subscription",
		err:        netlink.ErrDumpInterrupted,
		wantClosed: true,
	}, {
		desc: "other errors leave the subscription open",
		err:  unix.EINVAL,
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			var errorCallback func(error)
			subscribe := func(_ chan<- netlink.LinkUpdate, _ <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
				errorCallback = opts.ErrorCallback
				return nil
			}
			s, err := subscribeLinks(selfNetNS, subscribe)
			if err != nil {
				t.Fatalf("subscribeLinks() failed: %v", err)
			}
			defer s.close()
			errorCallback(tt.err)
			select {
			case <-s.done:
				if !tt.wantClosed {
					t.Errorf("subscribeLinks() closed the subscription after %v", tt.err)
				}
			default:
				if tt.wantClosed {
					t.Errorf("subscribeLinks() did not close the subscription after %v", tt.err)
				}
			}
			// netlink reports the failed receive on the closed socket
			// too. That must not replace the error that ended it.
			if tt.wantClosed {
				errorCallback(os.ErrClosed)
			}
			if got := s.err(); !errors.Is(got, tt.err) {
				t.Errorf("subscribeLinks() err() = %v, want %v", got, tt.err)
			}
		})
	}
}
