package vxlan

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
)

func TestVxlan(t *testing.T) {
	tests := []struct {
		expected VxLan
		found    *netlink.Vxlan
		same     bool
	}{
		{
			expected: VxLan{
				ID:     5001,
				IPAddr: net.IPv4(1, 1, 1, 1),
			},
			found: &netlink.Vxlan{
				VxlanId: 5001,
				Group:   net.IPv4(1, 1, 1, 1),
			},
			same: true,
		},
		{
			expected: VxLan{
				ID:     5001,
				IPAddr: net.IPv4(1, 1, 1, 1),
			},
			found: &netlink.Vxlan{
				VxlanId: 5002,
				Group:   net.IPv4(1, 1, 1, 1),
			},
			same: false,
		},
		{
			expected: VxLan{
				ID:     5001,
				IPAddr: net.IPv4(1, 1, 1, 1),
			},
			found: &netlink.Vxlan{
				VxlanId: 5001,
				Group:   net.IPv4(2, 2, 2, 2),
			},
			same: false,
		},
	}
	for i, tt := range tests {
		result := vxlanDifferent(tt.found, tt.expected)
		if result != tt.same {
			t.Errorf("#%d test failed", i)
		}
	}
}

// createTempNetNS creates a new network namespace bind-mounted to a path in t.TempDir().
// Skips the test if the process lacks CAP_NET_ADMIN / CAP_SYS_ADMIN.
func createTempNetNS(t *testing.T, name string) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root or unshare -rnm")
	}
	nsPath := filepath.Join(t.TempDir(), name)
	f, err := os.Create(nsPath)
	if err != nil {
		t.Fatalf("create ns mountpoint: %v", err)
	}
	f.Close()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origNS, err := netns.Get()
	if err != nil {
		t.Fatalf("get orig netns: %v", err)
	}
	defer origNS.Close()

	newNS, err := netns.New()
	if err != nil {
		t.Skipf("cannot create netns (run under unshare -rnm): %v", err)
	}
	defer newNS.Close()

	procNSPath := fmt.Sprintf("/proc/%d/task/%d/ns/net", os.Getpid(), unix.Gettid())
	if err := unix.Mount(procNSPath, nsPath, "none", unix.MS_BIND, ""); err != nil {
		_ = netns.Set(origNS)
		t.Skipf("cannot bind-mount netns (run under unshare -rnm): %v", err)
	}
	if err := netns.Set(origNS); err != nil {
		t.Fatalf("restore orig netns: %v", err)
	}

	t.Cleanup(func() {
		_ = unix.Unmount(nsPath, unix.MNT_DETACH)
	})
	return nsPath
}

func TestReconcilePodLinksNetNS(t *testing.T) {
	podNSPath := createTempNetNS(t, "pod1")
	resetCarrierTestState(t)

	// Stub out outbound RPCs so we don't try to dial 10.20.0.2.
	sender := newFakeCarrierSender(nil)
	sendWireCarrier = sender.send

	// Create a dummy parent interface in the current ("host") netns.
	parentName := "vxtest0"
	dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: parentName, MTU: 1500}}
	if err := netlink.LinkAdd(dummy); err != nil {
		t.Skipf("cannot add dummy link: %v", err)
	}
	t.Cleanup(func() {
		if l, err := netlink.LinkByName(parentName); err == nil {
			_ = netlink.LinkDel(l)
		}
	})
	parentLink, err := netlink.LinkByName(parentName)
	if err != nil {
		t.Fatalf("lookup dummy: %v", err)
	}
	if err := netlink.LinkSetUp(parentLink); err != nil {
		t.Fatalf("set dummy up: %v", err)
	}

	specs := []LinkSpec{
		{
			TopoNs:     "topo1",
			PodName:    "r1",
			NetNS:      podNSPath,
			IntfName:   "eth1",
			IntfIP:     "192.168.10.1/24",
			PeerNodeIP: "10.20.0.2",
			VNI:        101,
			LinkUID:    1,
			NodeIntf:   parentName,
		},
		{
			TopoNs:     "topo1",
			PodName:    "r1",
			NetNS:      podNSPath,
			IntfName:   "eth2",
			PeerNodeIP: "10.20.0.2",
			VNI:        102,
			LinkUID:    2,
			NodeIntf:   parentName,
		},
	}

	if err := ReconcilePodLinks("topo1", "r1", podNSPath, specs); err != nil {
		t.Fatalf("ReconcilePodLinks failed: %v", err)
	}

	// Verify host interfaces and tc filters exist.
	vxh1, vx1 := HostIntfNames("topo1", "r1", 1)
	if _, err := netlink.LinkByName(vxh1); err != nil {
		t.Fatalf("host veth %s missing: %v", vxh1, err)
	}
	if _, err := netlink.LinkByName(vx1); err != nil {
		t.Fatalf("host vxlan %s missing: %v", vx1, err)
	}

	// Helper to inspect eth1 flags inside podNSPath.
	getPodFlags := func(intf string) uint32 {
		t.Helper()
		var flags uint32
		podNs, err := ns.GetNS(podNSPath)
		if err != nil {
			t.Fatalf("open podNS: %v", err)
		}
		defer podNs.Close()
		if err := podNs.Do(func(_ ns.NetNS) error {
			l, err := netlink.LinkByName(intf)
			if err != nil {
				return err
			}
			flags = l.Attrs().RawFlags
			return nil
		}); err != nil {
			t.Fatalf("inspect %s: %v", intf, err)
		}
		return flags
	}

	// Initially eth1 should be admin UP and have carrier (IFF_LOWER_UP).
	flags := getPodFlags("eth1")
	if flags&unix.IFF_UP == 0 || flags&unix.IFF_LOWER_UP == 0 {
		t.Fatalf("initial eth1 flags = %#x, want IFF_UP|IFF_LOWER_UP", flags)
	}

	// 1. SetWireCarrier(PeerAdminUp=false) drives eth1 to NO-CARRIER while keeping IFF_UP!
	applied, err := SetWireCarrier(&mpb.WireCarrier{WireIfId: 0, LinkUid: 1, TopoNs: "topo1", PeerAdminUp: false})
	if err != nil || !applied {
		t.Fatalf("SetWireCarrier(false): applied=%t err=%v", applied, err)
	}
	flags = getPodFlags("eth1")
	if flags&unix.IFF_UP == 0 {
		t.Fatalf("after peer down, eth1 lost IFF_UP (flags=%#x)", flags)
	}
	if flags&unix.IFF_LOWER_UP != 0 {
		t.Fatalf("after peer down, eth1 still has IFF_LOWER_UP (flags=%#x)", flags)
	}

	// Bring peer back up -> eth1 regains carrier.
	applied, err = SetWireCarrier(&mpb.WireCarrier{WireIfId: 0, LinkUid: 1, TopoNs: "topo1", PeerAdminUp: true})
	if err != nil || !applied {
		t.Fatalf("SetWireCarrier(true): applied=%t err=%v", applied, err)
	}
	flags = getPodFlags("eth1")
	if flags&unix.IFF_LOWER_UP == 0 {
		t.Fatalf("after peer up, eth1 did not regain IFF_LOWER_UP (flags=%#x)", flags)
	}

	// 2. NOS shuts down eth1 -> fast-path reconcile AND daemon-restart adoption preserve admin-down.
	podNs, err := ns.GetNS(podNSPath)
	if err != nil {
		t.Fatalf("open podNS: %v", err)
	}
	if err := podNs.Do(func(_ ns.NetNS) error {
		l, err := netlink.LinkByName("eth1")
		if err != nil {
			return err
		}
		return netlink.LinkSetDown(l)
	}); err != nil {
		t.Fatalf("set eth1 down: %v", err)
	}
	podNs.Close()

	// Fast-path reconcile.
	if err := ReconcilePodLinks("topo1", "r1", podNSPath, specs); err != nil {
		t.Fatalf("fast-path ReconcilePodLinks failed: %v", err)
	}
	if getPodFlags("eth1")&unix.IFF_UP != 0 {
		t.Fatalf("fast-path reconcile forced eth1 admin-up")
	}

	// Simulate daemon restart by clearing in-memory activeLinks.
	var oldLinks []*Link
	activeLinks.mu.Lock()
	for k, l := range activeLinks.links {
		delete(activeLinks.links, k)
		oldLinks = append(oldLinks, l)
	}
	activeLinks.mu.Unlock()
	for _, l := range oldLinks {
		stopCarrier(l)
		if p := l.carrierPusher(); p != nil {
			<-p.Done()
		}
	}

	if err := ReconcilePodLinks("topo1", "r1", podNSPath, specs); err != nil {
		t.Fatalf("adoption ReconcilePodLinks failed: %v", err)
	}
	if getPodFlags("eth1")&unix.IFF_UP != 0 {
		t.Fatalf("adoption reconcile forced eth1 admin-up")
	}

	// 3. Peer IP migration recreates vx1 with new Group IP while keeping eth1.
	specs[0].PeerNodeIP = "10.20.0.3"
	if err := ReconcilePodLinks("topo1", "r1", podNSPath, specs); err != nil {
		t.Fatalf("migration ReconcilePodLinks failed: %v", err)
	}
	vxLink, err := netlink.LinkByName(vx1)
	if err != nil {
		t.Fatalf("lookup migrated vx1: %v", err)
	}
	if got := vxLink.(*netlink.Vxlan).Group; !got.Equal(net.ParseIP("10.20.0.3")) {
		t.Fatalf("migrated vx1 Group = %v, want 10.20.0.3", got)
	}

	// 4. DeletePodLinks removes host veth and vxlan devices.
	DeletePodLinks("topo1", "r1")
	if _, err := netlink.LinkByName(vxh1); err == nil {
		t.Fatalf("host veth %s still exists after DeletePodLinks", vxh1)
	}
	if _, err := netlink.LinkByName(vx1); err == nil {
		t.Fatalf("host vxlan %s still exists after DeletePodLinks", vx1)
	}
}
