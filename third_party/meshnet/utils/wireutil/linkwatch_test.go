package wireutil_test

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/containernetworking/plugins/pkg/testutils"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"
	"github.com/vishvananda/netlink"
)

// TestWatchAdminStateSurvivesOverflow checks that the watch still reports the
// current admin state after its netlink socket overflows. A slow consumer
// during a burst of link events makes the kernel drop events and fail the next
// read with ENOBUFS. The watch must then catch up with the current state rather
// than stop, or the peer end of a wire keeps a stale carrier for good.
func TestWatchAdminStateSurvivesOverflow(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	netNS, err := testutils.NewNS()
	if err != nil {
		t.Fatalf("Failed to create netns: %v", err)
	}
	defer func() { _ = netNS.Close() }()

	const ifName = "eth1"
	if err := netNS.Do(func(ns.NetNS) error {
		return netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: ifName}})
	}); err != nil {
		t.Fatalf("adding dummy %q failed: %v", ifName, err)
	}

	var (
		mu      sync.Mutex
		latest  bool
		seen    bool
		release = make(chan struct{})
		once    sync.Once
	)
	stop, err := wireutil.WatchAdminState(netNS.Path(), func(name string, adminUp bool) {
		// Stall the consumer until the burst is over, so that the
		// subscription socket overflows.
		<-release
		if name != ifName {
			return
		}
		mu.Lock()
		latest, seen = adminUp, true
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("WatchAdminState() failed: %v", err)
	}
	defer stop()
	defer once.Do(func() { close(release) })

	// Far more events than the 64-entry channel and the default socket
	// buffer can hold.
	for i := 0; i < 3000; i++ {
		setAdmin(t, netNS, ifName, i%2 == 0)
	}
	setAdmin(t, netNS, ifName, false)
	once.Do(func() { close(release) })

	waitFor := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			got, ok := latest, seen
			mu.Unlock()
			if ok && got == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("WatchAdminState(%q) last reported %s admin up=%t (seen=%t), want %t", netNS.Path(), ifName, latest, seen, want)
	}
	waitFor(false)

	// The watch keeps working after catching up.
	setAdmin(t, netNS, ifName, true)
	waitFor(true)
}
