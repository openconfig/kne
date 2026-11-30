package wireutil

import (
	"os"
	"path/filepath"
	"sync"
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
	err     error // if set, the subscription ends with this error
	failErr error // if set, subscribing fails with this error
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
		defer close(ch)
		for _, u := range s.updates {
			select {
			case ch <- u:
			case <-done:
				return
			}
		}
		if s.err != nil {
			opts.ErrorCallback(s.err)
			return
		}
		<-done
	}()
	return nil
}

func (f *fakeSubscriber) numCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func useFakeSubscriber(t *testing.T, f *fakeSubscriber) {
	t.Helper()
	oldSub, oldInit, oldMax := linkSubscribe, resubscribeInitialBackoff, resubscribeMaxBackoff
	linkSubscribe = f.subscribe
	resubscribeInitialBackoff, resubscribeMaxBackoff = time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		linkSubscribe, resubscribeInitialBackoff, resubscribeMaxBackoff = oldSub, oldInit, oldMax
	})
}

// selfNetNS is a network namespace path that any process can open.
const selfNetNS = "/proc/self/ns/net"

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
	useFakeSubscriber(t, f)

	changes := make(chan adminChange, 16)
	stop, err := WatchAdminState(selfNetNS, func(name string, adminUp bool) {
		changes <- adminChange{name, adminUp}
	})
	if err != nil {
		t.Fatalf("WatchAdminState() failed: %v", err)
	}
	defer stop()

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
		t.Errorf("WatchAdminState() changes diff (-want +got):\n%s", diff)
	}
	stop()
	if n := f.numCalls(); n != 3 {
		t.Errorf("WatchAdminState() subscribed %d times, want 3", n)
	}
	select {
	case c := <-changes:
		t.Errorf("unexpected admin change after stop: %+v", c)
	default:
	}
}

func TestWatchAdminStateStopWhileResubscribing(t *testing.T) {
	f := &fakeSubscriber{scripts: []fakeSubscription{
		{err: unix.ENOBUFS},
		{failErr: unix.EBUSY},
		{failErr: unix.EBUSY},
		{failErr: unix.EBUSY},
	}}
	useFakeSubscriber(t, f)
	stop, err := WatchAdminState(selfNetNS, func(string, bool) {})
	if err != nil {
		t.Fatalf("WatchAdminState() failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for f.numCalls() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop() did not return while the watch was resubscribing")
	}
}

func TestWatchAdminStateEndsWhenNetNSGone(t *testing.T) {
	nsPath := filepath.Join(t.TempDir(), "netns")
	if err := os.WriteFile(nsPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile() failed: %v", err)
	}
	f := &fakeSubscriber{scripts: []fakeSubscription{{err: unix.ENOBUFS}}}
	useFakeSubscriber(t, f)
	// Remove the path before the watch resubscribes.
	resubscribeInitialBackoff = 100 * time.Millisecond
	stop, err := WatchAdminState(nsPath, func(string, bool) {})
	if err != nil {
		t.Fatalf("WatchAdminState() failed: %v", err)
	}
	if err := os.Remove(nsPath); err != nil {
		t.Fatalf("Remove() failed: %v", err)
	}
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop() did not return")
	}
	if n := f.numCalls(); n != 1 {
		t.Errorf("WatchAdminState() subscribed %d times after the netns path was removed, want 1", n)
	}
}
