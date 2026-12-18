// Copyright 2026 Google LLC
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

package bridge

import (
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// testIfName is an interface that exists in every network namespace.
const testIfName = "lo"

// fakeSubscriber stands in for netlink.LinkSubscribeWithOptions. Each call
// takes the next script, sends its updates, and then either ends the
// subscription with err or keeps it open until done is closed.
type fakeSubscriber struct {
	mu           sync.Mutex
	scripts      []fakeSubscription
	listExisting []bool
}

type fakeSubscription struct {
	updates []netlink.LinkUpdate
	// blocking sends updates without watching done, as netlink does.
	blocking bool
	err      error // if set, the subscription ends with this error
	failErr  error // if set, subscribing fails with this error
	// closed, if set, is closed once the subscription has ended and the
	// link has closed done.
	closed chan struct{}
	// exited, if set, is closed when the subscription goroutine returns.
	exited chan struct{}
}

func (f *fakeSubscriber) subscribe(ch chan<- netlink.LinkUpdate, done <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
	f.mu.Lock()
	var s fakeSubscription
	if n := len(f.listExisting); n < len(f.scripts) {
		s = f.scripts[n]
	}
	f.listExisting = append(f.listExisting, opts.ListExisting)
	f.mu.Unlock()
	if s.failErr != nil {
		return s.failErr
	}
	go func() {
		if s.exited != nil {
			defer close(s.exited)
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

// calls returns the ListExisting option of each subscribe call so far.
func (f *fakeSubscriber) calls() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.listExisting...)
}

func testLinkWatchConfig(f *fakeSubscriber) linkWatchConfig {
	return linkWatchConfig{
		subscribe:      f.subscribe,
		initialBackoff: time.Millisecond,
		maxBackoff:     10 * time.Millisecond,
	}
}

// openTestLink opens a netlinkLink for testIfName with cfg.
func openTestLink(t *testing.T, cfg linkWatchConfig) *netlinkLink {
	t.Helper()
	l, err := newNetlinkLink(testIfName, cfg)
	if err != nil {
		t.Fatalf("newNetlinkLink(%q) failed: %v", testIfName, err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l.(*netlinkLink)
}

// testIfIndex returns the index of testIfName.
func testIfIndex(t *testing.T) int32 {
	t.Helper()
	l, err := netlink.LinkByName(testIfName)
	if err != nil {
		t.Fatalf("LinkByName(%q) failed: %v", testIfName, err)
	}
	return int32(l.Attrs().Index)
}

func linkUpdate(index int32, flags uint32) netlink.LinkUpdate {
	return netlink.LinkUpdate{
		IfInfomsg: nl.IfInfomsg{IfInfomsg: unix.IfInfomsg{Index: index, Flags: flags}},
		Header:    unix.NlMsghdr{Type: unix.RTM_NEWLINK},
		Link:      &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: int(index)}},
	}
}

// waitClosed fails the test if ch is not closed within 5 seconds.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestNetlinkLinkResubscribes(t *testing.T) {
	const (
		adminUp = unix.IFF_UP
		carrier = unix.IFF_UP | unix.IFF_LOWER_UP
	)
	idx := testIfIndex(t)
	other := idx + 1000
	f := &fakeSubscriber{scripts: []fakeSubscription{{
		// The first subscription sees carrier, then overflows.
		updates: []netlink.LinkUpdate{linkUpdate(idx, carrier)},
		err:     unix.ENOBUFS,
	}, {
		// Subscribing again fails once.
		failErr: unix.EBUSY,
	}, {
		// The listing of the next subscription shows that carrier went
		// away while no subscription was reading.
		updates: []netlink.LinkUpdate{
			linkUpdate(other, carrier),
			linkUpdate(idx, adminUp),
		},
	}}}
	l := openTestLink(t, testLinkWatchConfig(f))

	want := LinkObservation{AdminUp: true, Carrier: false}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got, ok := <-l.Events():
			if !ok {
				t.Fatal("Events() closed after the subscription ended, want it kept open")
			}
			if got == want {
				calls := f.calls()
				if len(calls) != 3 || calls[0] || !calls[1] || !calls[2] {
					t.Errorf("subscribe calls ListExisting = %v, want [false true true]", calls)
				}
				return
			}
		case <-deadline:
			t.Fatalf("Events() never delivered %+v", want)
		}
	}
}

func TestNetlinkLinkCloseDuringBackoff(t *testing.T) {
	closed := make(chan struct{})
	f := &fakeSubscriber{scripts: []fakeSubscription{{err: unix.ENOBUFS, closed: closed}}}
	cfg := testLinkWatchConfig(f)
	// Far longer than the test waits for Close.
	cfg.initialBackoff, cfg.maxBackoff = time.Minute, time.Minute
	l := openTestLink(t, cfg)
	// The subscription ended and the link closed it, so it is about to
	// wait out the backoff.
	waitClosed(t, closed, "the first subscription to be closed")
	stopped := make(chan struct{})
	go func() {
		_ = l.Close()
		close(stopped)
	}()
	waitClosed(t, stopped, "Close() to interrupt the resubscribe backoff")
	if _, ok := <-l.Events(); ok {
		t.Error("Events() still open after Close()")
	}
	if n := len(f.calls()); n != 1 {
		t.Errorf("subscribed %d times, want 1", n)
	}
}

func TestNetlinkLinkCloseDrainsUpdates(t *testing.T) {
	idx := testIfIndex(t)
	// More updates than the subscription channel holds, sent the way
	// netlink sends them: blocking, without watching done.
	var updates []netlink.LinkUpdate
	for i := 0; i < 200; i++ {
		updates = append(updates, linkUpdate(idx, uint32(i%2)*unix.IFF_UP))
	}
	exited := make(chan struct{})
	f := &fakeSubscriber{scripts: []fakeSubscription{{updates: updates, blocking: true, exited: exited}}}
	l := openTestLink(t, testLinkWatchConfig(f))
	stopped := make(chan struct{})
	go func() {
		_ = l.Close()
		close(stopped)
	}()
	waitClosed(t, stopped, "Close() to return")
	waitClosed(t, exited, "the subscription goroutine to exit after Close()")
}

func TestLinkSubscriptionErrors(t *testing.T) {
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
			l := &netlinkLink{ifName: testIfName, cfg: linkWatchConfig{
				subscribe: func(_ chan<- netlink.LinkUpdate, _ <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
					errorCallback = opts.ErrorCallback
					return nil
				},
			}}
			s, err := l.subscribe(true)
			if err != nil {
				t.Fatalf("subscribe() failed: %v", err)
			}
			defer s.close()
			errorCallback(tt.err)
			select {
			case <-s.done:
				if !tt.wantClosed {
					t.Errorf("subscription closed after %v, want it open", tt.err)
				}
			default:
				if tt.wantClosed {
					t.Errorf("subscription still open after %v, want it closed", tt.err)
				}
			}
			// netlink reports the failed receive on the closed socket
			// too. That must not replace the error that ended it.
			if tt.wantClosed {
				errorCallback(os.ErrClosed)
			}
			if got := s.err(); !errors.Is(got, tt.err) {
				t.Errorf("subscription err() = %v, want %v", got, tt.err)
			}
		})
	}
}
