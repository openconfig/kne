package vxlan

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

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

	// Verify host interfaces and bidirectional tc mirred filters exist.
	vxh1, vx1 := HostIntfNames("topo1", "r1", 1)
	vxh1Link, err := netlink.LinkByName(vxh1)
	if err != nil {
		t.Fatalf("host veth %s missing: %v", vxh1, err)
	}
	vx1Link, err := netlink.LinkByName(vx1)
	if err != nil {
		t.Fatalf("host vxlan %s missing: %v", vx1, err)
	}
	for _, pair := range []struct {
		src, dst netlink.Link
	}{{vxh1Link, vx1Link}, {vx1Link, vxh1Link}} {
		filters, err := listIngressFilters(pair.src)
		if err != nil {
			t.Fatalf("listIngressFilters(%s): %v", pair.src.Attrs().Name, err)
		}
		if len(filters) != 1 {
			t.Fatalf("expected 1 ingress filter on %s, got %d", pair.src.Attrs().Name, len(filters))
		}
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

	// 4. RemoveLink cleans up host veth and vxlan even on an activeLinks cache miss.
	vxh2, vx2 := HostIntfNames("topo1", "r1", 2)
	activeLinks.mu.Lock()
	l2 := activeLinks.links[linkKey{topoNs: "topo1", linkUID: 2}]
	delete(activeLinks.links, linkKey{topoNs: "topo1", linkUID: 2})
	activeLinks.mu.Unlock()
	stopCarrier(l2)
	RemoveLink("topo1", "r1", 2)
	if _, err := netlink.LinkByName(vxh2); err == nil {
		t.Fatalf("host veth %s still exists after cache-miss RemoveLink", vxh2)
	}
	if _, err := netlink.LinkByName(vx2); err == nil {
		t.Fatalf("host vxlan %s still exists after cache-miss RemoveLink", vx2)
	}

	// 5. DeletePodLinks removes remaining host veth and vxlan devices.
	DeletePodLinks("topo1", "r1")
	if _, err := netlink.LinkByName(vxh1); err == nil {
		t.Fatalf("host veth %s still exists after DeletePodLinks", vxh1)
	}
	if _, err := netlink.LinkByName(vx1); err == nil {
		t.Fatalf("host vxlan %s still exists after DeletePodLinks", vx1)
	}
}

// TestReconcilePodLinksDataPlaneNetNS verifies end-to-end packet forwarding
// across two simulated host netnses connected by an underlay veth, each
// plumbing a pod via ReconcilePodLinks (veth + tc mirred + host vxlan).
func TestReconcilePodLinksDataPlaneNetNS(t *testing.T) {
	h1Path := createTempNetNS(t, "h1")
	h2Path := createTempNetNS(t, "h2")
	p1Path := createTempNetNS(t, "p1")
	p2Path := createTempNetNS(t, "p2")
	resetCarrierTestState(t)

	sendWireCarrier = newFakeCarrierSender(nil).send

	h1NS, err := ns.GetNS(h1Path)
	if err != nil {
		t.Fatalf("open h1: %v", err)
	}
	defer h1NS.Close()
	h2NS, err := ns.GetNS(h2Path)
	if err != nil {
		t.Fatalf("open h2: %v", err)
	}
	defer h2NS.Close()
	p1NS, err := ns.GetNS(p1Path)
	if err != nil {
		t.Fatalf("open p1: %v", err)
	}
	defer p1NS.Close()
	p2NS, err := ns.GetNS(p2Path)
	if err != nil {
		t.Fatalf("open p2: %v", err)
	}
	defer p2NS.Close()

	// Create underlay veth u1 (in h1: 10.30.0.1/24) <-> u2 (in h2: 10.30.0.2/24).
	if err := h1NS.Do(func(_ ns.NetNS) error {
		veth := &netlink.Veth{
			LinkAttrs:     netlink.LinkAttrs{Name: "u1"},
			PeerName:      "u2",
			PeerNamespace: netlink.NsFd(h2NS.Fd()),
		}
		if err := netlink.LinkAdd(veth); err != nil {
			return err
		}
		u1, err := netlink.LinkByName("u1")
		if err != nil {
			return err
		}
		if err := netlink.LinkSetUp(u1); err != nil {
			return err
		}
		addr, _ := netlink.ParseAddr("10.30.0.1/24")
		return netlink.AddrAdd(u1, addr)
	}); err != nil {
		t.Fatalf("setup u1: %v", err)
	}
	if err := h2NS.Do(func(_ ns.NetNS) error {
		u2, err := netlink.LinkByName("u2")
		if err != nil {
			return err
		}
		if err := netlink.LinkSetUp(u2); err != nil {
			return err
		}
		addr, _ := netlink.ParseAddr("10.30.0.2/24")
		return netlink.AddrAdd(u2, addr)
	}); err != nil {
		t.Fatalf("setup u2: %v", err)
	}

	// Plumb p1 on h1 and p2 on h2 via ReconcilePodLinks.
	if err := h1NS.Do(func(_ ns.NetNS) error {
		return ReconcilePodLinks("dp", "p1", p1Path, []LinkSpec{{
			TopoNs:     "dp",
			PodName:    "p1",
			NetNS:      p1Path,
			IntfName:   "eth1",
			IntfIP:     "192.168.55.1/24",
			PeerNodeIP: "10.30.0.2",
			VNI:        555,
			LinkUID:    1,
			NodeIntf:   "u1",
		}})
	}); err != nil {
		t.Fatalf("ReconcilePodLinks(p1): %v", err)
	}
	if err := h2NS.Do(func(_ ns.NetNS) error {
		return ReconcilePodLinks("dp", "p2", p2Path, []LinkSpec{{
			TopoNs:     "dp",
			PodName:    "p2",
			NetNS:      p2Path,
			IntfName:   "eth1",
			IntfIP:     "192.168.55.2/24",
			PeerNodeIP: "10.30.0.1",
			VNI:        555,
			LinkUID:    2,
			NodeIntf:   "u2",
		}})
	}); err != nil {
		t.Fatalf("ReconcilePodLinks(p2): %v", err)
	}

	// Listen on UDP in p2 and send from p1 across the VXLAN tunnel.
	recvCh := make(chan string, 1)
	errCh := make(chan error, 1)
	readyCh := make(chan struct{})
	go func() {
		errCh <- p2NS.Do(func(_ ns.NetNS) error {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("192.168.55.2"), Port: 9999})
			if err != nil {
				return err
			}
			defer conn.Close()
			close(readyCh)
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 64)
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return err
			}
			recvCh <- string(buf[:n])
			return nil
		})
	}()
	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("listener setup in p2 failed: %v", err)
	}

	if err := p1NS.Do(func(_ ns.NetNS) error {
		conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.ParseIP("192.168.55.1")}, &net.UDPAddr{IP: net.ParseIP("192.168.55.2"), Port: 9999})
		if err != nil {
			return err
		}
		defer conn.Close()
		_, err = conn.Write([]byte("hello-vxlan"))
		return err
	}); err != nil {
		t.Fatalf("send UDP from p1: %v", err)
	}

	if err := <-errCh; err != nil {
		t.Fatalf("receive UDP in p2 across VXLAN failed: %v", err)
	}
	if got := <-recvCh; got != "hello-vxlan" {
		t.Fatalf("received payload = %q, want %q", got, "hello-vxlan")
	}
}
