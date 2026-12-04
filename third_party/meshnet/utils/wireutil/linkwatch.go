package wireutil

import (
	"errors"
	"fmt"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// AdminStateFunc is called with the name of an interface and whether it is
// administratively up (IFF_UP).
type AdminStateFunc func(ifName string, adminUp bool)

// subscribeFunc subscribes to link updates, like
// netlink.LinkSubscribeWithOptions.
type subscribeFunc func(ch chan<- netlink.LinkUpdate, done <-chan struct{}, opts netlink.LinkSubscribeOptions) error

// watchConfig holds what tests replace in a watch.
type watchConfig struct {
	subscribe subscribeFunc
	// initialBackoff and maxBackoff bound the wait before resubscribing
	// after a subscription ends.
	initialBackoff time.Duration
	maxBackoff     time.Duration
}

var defaultWatchConfig = watchConfig{
	subscribe:      netlink.LinkSubscribeWithOptions,
	initialBackoff: 100 * time.Millisecond,
	maxBackoff:     5 * time.Second,
}

// WatchAdminState reports the admin state (IFF_UP) of the interfaces in the
// network namespace at nsPath. onChange is called once for every interface
// that exists when the watch starts, and then whenever an interface appears or
// its admin state changes. Carrier (IFF_LOWER_UP) changes are deliberately not
// reported, so that carrier set on an interface never echoes back as an admin
// change. onChange is called from a single goroutine.
//
// The netlink subscription can end on its own, most often with ENOBUFS when
// events arrive faster than they are read and the kernel drops some. The watch
// then subscribes again and lists the existing interfaces, so onChange catches
// up with any admin change it missed.
//
// The watch ends when stop is called or when nsPath no longer exists, after
// which onChange is no longer called. stop waits for the watch to end and may
// be called more than once.
func WatchAdminState(nsPath string, onChange AdminStateFunc) (stop func(), err error) {
	cancel, finished, err := watchAdminState(nsPath, onChange, defaultWatchConfig)
	if err != nil {
		return nil, err
	}
	return func() {
		cancel()
		<-finished
	}, nil
}

// watchAdminState is WatchAdminState with a config. cancel ends the watch
// without waiting, and may be called more than once. finished is closed when
// the watch has ended, whether cancel was called or not.
func watchAdminState(nsPath string, onChange AdminStateFunc, cfg watchConfig) (cancel func(), finished <-chan struct{}, err error) {
	sub, err := subscribeLinks(nsPath, cfg.subscribe)
	if err != nil {
		return nil, nil, err
	}
	done := make(chan struct{})
	fin := make(chan struct{})
	go func() {
		defer close(fin)
		w := newAdminWatcher(onChange)
		backoff := cfg.initialBackoff
		for {
			start := time.Now()
			w.consume(sub.updates, done)
			sub.close()
			// netlink sends updates without watching done, so drain them
			// until it notices the closed socket and closes the channel.
			// Otherwise a send blocked on a full channel leaks its
			// goroutine.
			for range sub.updates {
			}
			select {
			case <-done:
				return
			default:
			}
			if time.Since(start) > cfg.maxBackoff {
				backoff = cfg.initialBackoff
			}
			log.Warnf("WatchAdminState(%s): netlink subscription ended (%v); resubscribing to catch up on admin state", nsPath, sub.err())
			for {
				select {
				case <-done:
					return
				case <-time.After(backoff):
				}
				backoff = min(backoff*2, cfg.maxBackoff)
				next, err := subscribeLinks(nsPath, cfg.subscribe)
				if err == nil {
					sub = next
					break
				}
				if errors.Is(err, unix.ENOENT) {
					log.Infof("WatchAdminState(%s): netns is gone; ending watch", nsPath)
					return
				}
				log.Warnf("WatchAdminState(%s): resubscribing failed, retrying in %v: %v", nsPath, backoff, err)
			}
		}
	}()

	var once sync.Once
	return func() { once.Do(func() { close(done) }) }, fin, nil
}

// linkSubscription is one netlink link subscription in a network namespace.
type linkSubscription struct {
	updates chan netlink.LinkUpdate
	done    chan struct{}
	once    sync.Once

	mu      sync.Mutex
	lastErr error
}

// subscribeLinks subscribes to link updates in the network namespace at
// nsPath, starting with the existing links.
func subscribeLinks(nsPath string, subscribe subscribeFunc) (*linkSubscription, error) {
	nsh, err := netns.GetFromPath(nsPath)
	if err != nil {
		return nil, fmt.Errorf("could not open netns %s: %w", nsPath, err)
	}
	// The subscription socket is created inside the namespace while
	// subscribing, so the handle is not needed afterwards.
	defer func() { _ = nsh.Close() }()

	s := &linkSubscription{
		updates: make(chan netlink.LinkUpdate, 64),
		done:    make(chan struct{}),
	}
	if err := subscribe(s.updates, s.done, netlink.LinkSubscribeOptions{
		Namespace:    &nsh,
		ListExisting: true,
		ErrorCallback: func(err error) {
			log.Debugf("WatchAdminState(%s): netlink subscription error: %v", nsPath, err)
			s.mu.Lock()
			defer s.mu.Unlock()
			select {
			case <-s.done:
				// Closing the socket makes the next receive fail. Keep
				// the error that ended the subscription instead.
				return
			default:
			}
			s.lastErr = err
			// A link changed during the listing, which may then have
			// left it out. Subscribe again for a complete listing.
			if errors.Is(err, netlink.ErrDumpInterrupted) {
				s.close()
			}
		},
	}); err != nil {
		s.close()
		return nil, fmt.Errorf("could not subscribe to links in netns %s: %w", nsPath, err)
	}
	return s, nil
}

// close releases the subscription's socket. It may be called more than once.
func (s *linkSubscription) close() {
	s.once.Do(func() { close(s.done) })
}

// err returns the last error reported by the subscription.
func (s *linkSubscription) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

// adminWatcher turns link updates into admin state changes. It remembers the
// last reported state of each link across subscriptions, so the listing that
// starts a new subscription reports only what changed.
type adminWatcher struct {
	onChange AdminStateFunc
	links    map[int32]linkState
}

type linkState struct {
	name    string
	adminUp bool
}

func newAdminWatcher(onChange AdminStateFunc) *adminWatcher {
	return &adminWatcher{onChange: onChange, links: map[int32]linkState{}}
}

// consume calls onChange for admin state transitions in updates until updates
// or done is closed. Once done is closed, onChange is not called again.
func (w *adminWatcher) consume(updates <-chan netlink.LinkUpdate, done <-chan struct{}) {
	for {
		// select picks among ready cases at random, so check done
		// first.
		select {
		case <-done:
			return
		default:
		}
		select {
		case <-done:
			return
		case u, ok := <-updates:
			if !ok {
				return
			}
			w.update(u)
		}
	}
}

func (w *adminWatcher) update(u netlink.LinkUpdate) {
	idx := u.Index
	if u.Header.Type == unix.RTM_DELLINK {
		delete(w.links, idx)
		return
	}
	cur := linkState{
		name:    u.Attrs().Name,
		adminUp: u.Flags&unix.IFF_UP != 0,
	}
	if prev, ok := w.links[idx]; ok && prev == cur {
		return
	}
	w.links[idx] = cur
	w.onChange(cur.name, cur.adminUp)
}

// watchAdminUpdates calls onChange for admin state transitions in updates
// until updates is closed.
func watchAdminUpdates(updates <-chan netlink.LinkUpdate, onChange AdminStateFunc) {
	newAdminWatcher(onChange).consume(updates, nil)
}
