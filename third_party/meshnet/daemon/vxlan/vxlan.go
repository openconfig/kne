// Package vxlan implements VXLAN overlay link creation, host-side veth+tc wiring,
// and carrier propagation for the meshnet daemon.
package vxlan

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/safchain/ethtool"
	log "github.com/sirupsen/logrus"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/openconfig/kne/third_party/meshnet/daemon/carrier"
	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"
)

const (
	// HostVethPrefix is the interface-name prefix for host-side VXLAN veth ends.
	HostVethPrefix = "mnvh-"
	// HostVxlanPrefix is the interface-name prefix for host-side VXLAN devices.
	HostVxlanPrefix = "mnvx-"
)

var vxLanOvrlyLogger = log.WithFields(log.Fields{"daemon": "meshnetd", "overlay": "vxLAN"})

var txOffloadDisabledMap = map[string]bool{
	"tx-checksum-ipv4":             false,
	"tx-checksum-ipv6":             false,
	"tx-checksum-ip-generic":       false,
	"tx-tcp-segmentation":          false,
	"tx-tcp6-segmentation":         false,
	"tx-checksum-fcoe-crc":         false,
	"tx-checksum-sctp":             false,
	"tx-tcp-ecn-segmentation":      false,
	"tx-tcp-mangleid-segmentation": false,
}

// VxLan represents the configuration for a VXLAN overlay interface.
type VxLan struct {
	ParentIF string
	IPAddr   net.IP
	ID       int
}

// LinkSpec describes the desired state of one cross-node VXLAN link on a local pod.
type LinkSpec struct {
	TopoNs     string
	PodName    string
	NetNS      string
	IntfName   string
	IntfIP     string
	PeerNodeIP string
	VNI        int
	LinkUID    int64
	MTU        int
	NodeIntf   string
}

// linkKey uniquely identifies a cross-node VXLAN link on this node.
type linkKey struct {
	topoNs  string
	linkUID int64
}

// Link tracks a plumbed cross-node VXLAN link in memory so steady-state reconciles
// skip already-configured links in O(1) without netns switches or netlink writes.
type Link struct {
	TopoNs       string
	PodName      string
	NetNS        string
	IntfName     string
	LinkUID      int64
	PeerNodeIP   string
	VNI          int
	HostVethName string
	HostVxName   string

	mu             sync.Mutex
	carrier        *carrier.Pusher
	carrierStopped bool
}

type linkRegistry struct {
	mu    sync.Mutex
	links map[linkKey]*Link
}

var activeLinks = &linkRegistry{links: map[linkKey]*Link{}}

// defaultParentCache caches the host's default-route interface name so reconcile
// does not issue RouteGet(1.1.1.1) on every link.
var defaultParentCache = struct {
	mu   sync.Mutex
	intf string
}{}

// InitLogger initializes the logrus logger for the VXLAN overlay daemon.
func InitLogger() {
	vxLanOvrlyLogger = log.WithFields(log.Fields{"daemon": "meshnetd", "overlay": "vxLAN"})
}

// HostIntfNames computes deterministic host-netns interface names (<=15 chars) for
// a pod's cross-node VXLAN link: the host end of the pod veth pair (mnvh-...) and
// the host VXLAN device (mnvx-...).
func HostIntfNames(kubeNs, podName string, linkUID int64) (hostVethName, hostVxName string) {
	sum := hostLinkHash(kubeNs, podName, linkUID)
	return fmt.Sprintf("%s%08x", HostVethPrefix, sum), fmt.Sprintf("%s%08x", HostVxlanPrefix, sum)
}

func tempPodVethName(kubeNs, podName string, linkUID int64) string {
	return fmt.Sprintf("mnvp-%08x", hostLinkHash(kubeNs, podName, linkUID))
}

func hostLinkHash(kubeNs, podName string, linkUID int64) uint32 {
	h := fnv.New32a()
	fmt.Fprintf(h, "%s/%s/%d", kubeNs, podName, linkUID)
	return h.Sum32()
}

// disableIPv6 disables IPv6 on a host-side transit interface (mnvh-* / mnvx-*)
// before LinkSetUp so the host kernel does not assign fe80::/64 or emit
// unsolicited ICMPv6 DAD/RS/MLDv2 frames into the pod or across the tunnel.
func disableIPv6(devName string) {
	path := filepath.Join("/proc/sys/net/ipv6/conf", devName, "disable_ipv6")
	if err := os.WriteFile(path, []byte("1\n"), 0o644); err != nil && !os.IsNotExist(err) {
		vxLanOvrlyLogger.Debugf("failed to disable IPv6 on host device %s: %v", devName, err)
	}
}

func resolveParentIF(nodeIntf string) (netlink.Link, error) {
	if nodeIntf != "" {
		l, err := netlink.LinkByName(nodeIntf)
		if err != nil {
			return nil, fmt.Errorf("failed to get parent interface %s: %w", nodeIntf, err)
		}
		return l, nil
	}

	defaultParentCache.mu.Lock()
	cached := defaultParentCache.intf
	defaultParentCache.mu.Unlock()

	if cached != "" {
		if l, err := netlink.LinkByName(cached); err == nil {
			return l, nil
		}
	}

	_, srcIntf, err := getSource()
	if err != nil {
		return nil, err
	}
	l, err := netlink.LinkByName(srcIntf)
	if err != nil {
		return nil, fmt.Errorf("failed to get default parent interface %s: %w", srcIntf, err)
	}

	defaultParentCache.mu.Lock()
	defaultParentCache.intf = srcIntf
	defaultParentCache.mu.Unlock()
	return l, nil
}

// ReconcilePodLinks reconciles all cross-node VXLAN links for a single local pod.
//
// Each link is plumbed as:
//
//	[pod netns] ethX <--veth--> [host netns] mnvh-<hash> <--tc mirred--> mnvx-<hash>
//
// Already-registered links whose (NetNS, IntfName, PeerNodeIP, VNI) match are skipped
// in O(1) with zero netns switches or netlink calls. New or updated links are batched
// so the pod netns is entered at most twice (once to inspect, once to rename and bring
// up newly created interfaces). Already-existing pod interfaces are never forced
// admin-up, preserving NOS admin-down state across reconciles and daemon restarts.
func ReconcilePodLinks(topoNs, podName, netNS string, specs []LinkSpec) error {
	if len(specs) == 0 {
		return nil
	}

	// Fast path: filter out links that are already registered and unchanged.
	var pending []LinkSpec
	activeLinks.mu.Lock()
	for _, spec := range specs {
		key := linkKey{topoNs: topoNs, linkUID: spec.LinkUID}
		if cur, ok := activeLinks.links[key]; ok &&
			cur.NetNS == netNS &&
			cur.IntfName == spec.IntfName &&
			cur.PeerNodeIP == spec.PeerNodeIP &&
			cur.VNI == spec.VNI {
			continue
		}
		pending = append(pending, spec)
	}
	activeLinks.mu.Unlock()

	if len(pending) == 0 {
		return nil
	}

	// Pre-validate all specs and resolve parent interfaces before mutating any links
	// so invalid input cannot strand a partial batch.
	type validatedSpec struct {
		spec     LinkSpec
		ipNet    *net.IPNet
		peerIP   net.IP
		parentIF netlink.Link
	}
	validated := make([]validatedSpec, 0, len(pending))
	parentCache := make(map[string]netlink.Link)
	for _, spec := range pending {
		var ipNet *net.IPNet
		if spec.IntfIP != "" {
			ipAddr, ipSubnet, err := net.ParseCIDR(spec.IntfIP)
			if err != nil {
				return fmt.Errorf("error parsing CIDR %s for %s@%s: %w", spec.IntfIP, podName, spec.IntfName, err)
			}
			ipNet = &net.IPNet{IP: ipAddr, Mask: ipSubnet.Mask}
		}

		peerIP := net.ParseIP(spec.PeerNodeIP)
		if peerIP == nil {
			return fmt.Errorf("invalid peer VTEP IP %q for %s@%s", spec.PeerNodeIP, podName, spec.IntfName)
		}

		parentIF, ok := parentCache[spec.NodeIntf]
		if !ok {
			var err error
			parentIF, err = resolveParentIF(spec.NodeIntf)
			if err != nil {
				return err
			}
			parentCache[spec.NodeIntf] = parentIF
		}

		validated = append(validated, validatedSpec{
			spec:     spec,
			ipNet:    ipNet,
			peerIP:   peerIP,
			parentIF: parentIF,
		})
	}

	podNs, err := ns.GetNS(netNS)
	if err != nil {
		return fmt.Errorf("could not open netns %s: %w", netNS, err)
	}
	defer podNs.Close()

	// Inspect all existing interfaces inside podNs in a single netns switch.
	existingPodLinks := make(map[string]string) // name -> link type
	if err := podNs.Do(func(_ ns.NetNS) error {
		list, err := netlink.LinkList()
		if err != nil {
			return err
		}
		for _, l := range list {
			existingPodLinks[l.Attrs().Name] = l.Type()
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to list links in netns %s: %w", netNS, err)
	}

	txqLen := wireutil.GetLinkTxQLen()
	type pendingPodLink struct {
		tempName  string
		finalName string
		ipNet     *net.IPNet
	}
	var toFinalize []pendingPodLink
	var stalePodIntfs []string

	// Identify any non-veth interfaces in podNs that need to be removed before
	// creating the veth pair (e.g., migrating from bare vxlan or TAP).
	for _, vs := range validated {
		if typ, exists := existingPodLinks[vs.spec.IntfName]; exists && typ != "veth" {
			stalePodIntfs = append(stalePodIntfs, vs.spec.IntfName)
			delete(existingPodLinks, vs.spec.IntfName)
		}
	}
	if len(stalePodIntfs) > 0 {
		if err := podNs.Do(func(_ ns.NetNS) error {
			for _, name := range stalePodIntfs {
				if l, err := netlink.LinkByName(name); err == nil {
					vxLanOvrlyLogger.Infof("Removing stale non-veth interface %s (%s) from %s", name, l.Type(), netNS)
					if err := netlink.LinkDel(l); err != nil {
						return fmt.Errorf("failed to delete stale interface %s: %w", name, err)
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	var toRegister []*Link

	for _, vs := range validated {
		spec := vs.spec
		hostVethName, hostVxName := HostIntfNames(topoNs, podName, spec.LinkUID)
		tempName := tempPodVethName(topoNs, podName, spec.LinkUID)

		vxLink, vxCreated, err := ensureHostVxlan(hostVxName, vs.parentIF.Attrs().Index, vs.peerIP, spec.VNI, spec.MTU, txqLen)
		if err != nil {
			return fmt.Errorf("ensuring host vxlan %s for %s@%s: %w", hostVxName, podName, spec.IntfName, err)
		}

		effectiveMTU := vxLink.Attrs().MTU

		// Check whether the host veth + pod veth pair already exists:
		// - adopted: final IntfName is already in podNs with host veth present
		//   (daemon restart or peer VTEP update; never force admin-up).
		// - resumingTemp: an earlier partial batch created the veth with tempName
		//   before failing; finish renaming/bringing it up inside podNs.Do.
		vxhLink, vxhErr := netlink.LinkByName(hostVethName)
		_, podHasFinal := existingPodLinks[spec.IntfName]
		_, podHasTemp := existingPodLinks[tempName]
		adopted := vxhErr == nil && vxhLink.Type() == "veth" && podHasFinal
		resumingTemp := !adopted && vxhErr == nil && vxhLink.Type() == "veth" && podHasTemp

		if !adopted && !resumingTemp {
			// Clean up any half-plumbed leftover before creating the fresh pair.
			if vxhErr == nil {
				_ = netlink.LinkDel(vxhLink)
			}
			if podHasFinal || podHasTemp {
				_ = podNs.Do(func(_ ns.NetNS) error {
					for _, n := range []string{spec.IntfName, tempName} {
						if l, err := netlink.LinkByName(n); err == nil {
							_ = netlink.LinkDel(l)
						}
					}
					return nil
				})
			}

			veth := &netlink.Veth{
				LinkAttrs: netlink.LinkAttrs{
					Name:   hostVethName,
					MTU:    effectiveMTU,
					TxQLen: txqLen,
				},
				PeerName:      tempName,
				PeerNamespace: netlink.NsFd(podNs.Fd()),
				PeerTxQLen:    txqLen,
			}
			if err := netlink.LinkAdd(veth); err != nil {
				return fmt.Errorf("failed to create veth pair %s <-> %s in %s: %w", hostVethName, tempName, netNS, err)
			}
			vxhLink, err = netlink.LinkByName(hostVethName)
			if err != nil {
				return fmt.Errorf("failed to look up host veth %s: %w", hostVethName, err)
			}
			disableIPv6(hostVethName)
			if err := netlink.LinkSetUp(vxhLink); err != nil {
				return fmt.Errorf("failed to set host veth %s up: %w", hostVethName, err)
			}
			toFinalize = append(toFinalize, pendingPodLink{tempName: tempName, finalName: spec.IntfName, ipNet: vs.ipNet})
		} else if resumingTemp {
			disableIPv6(hostVethName)
			if err := netlink.LinkSetUp(vxhLink); err != nil {
				return fmt.Errorf("failed to set resumed host veth %s up: %w", hostVethName, err)
			}
			toFinalize = append(toFinalize, pendingPodLink{tempName: tempName, finalName: spec.IntfName, ipNet: vs.ipNet})
		}

		// Ensure bidirectional tc mirred redirect between hostVethName and hostVxName.
		vxhFresh := !adopted && !resumingTemp
		if err := ensureTCBidirectionalRedirect(vxhLink, vxLink, vxhFresh, vxCreated); err != nil {
			return fmt.Errorf("failed to wire tc redirect %s <-> %s: %w", hostVethName, hostVxName, err)
		}

		vxLanOvrlyLogger.Infof("Configured VXLAN link %s@%s (UID %d, VNI %d, peer %s, vxh=%s, vx=%s, adopted=%t, vxCreated=%t)",
			podName, spec.IntfName, spec.LinkUID, spec.VNI, spec.PeerNodeIP, hostVethName, hostVxName, adopted, vxCreated)

		toRegister = append(toRegister, &Link{
			TopoNs:       topoNs,
			PodName:      podName,
			NetNS:        netNS,
			IntfName:     spec.IntfName,
			LinkUID:      spec.LinkUID,
			PeerNodeIP:   spec.PeerNodeIP,
			VNI:          spec.VNI,
			HostVethName: hostVethName,
			HostVxName:   hostVxName,
		})
	}

	// Rename, configure, and bring up all newly created pod interfaces in a single netns switch.
	if len(toFinalize) > 0 {
		if err := podNs.Do(func(_ ns.NetNS) error {
			etlHndl, etlErr := ethtool.NewEthtool()
			if etlErr != nil {
				vxLanOvrlyLogger.Warnf("failed to initialize ethtool in %s: %v", netNS, etlErr)
			} else {
				defer etlHndl.Close()
			}
			for _, pl := range toFinalize {
				podLink, err := netlink.LinkByName(pl.tempName)
				if err != nil {
					return fmt.Errorf("failed to look up %q in %s: %w", pl.tempName, netNS, err)
				}
				if err := netlink.LinkSetName(podLink, pl.finalName); err != nil {
					return fmt.Errorf("failed to rename %q -> %q in %s: %w", pl.tempName, pl.finalName, netNS, err)
				}
				if err := netlink.LinkSetTxQLen(podLink, txqLen); err != nil {
					vxLanOvrlyLogger.Warnf("failed to set txqueuelen %d on %s in %s: %v", txqLen, pl.finalName, netNS, err)
				}
				if etlHndl != nil {
					if err := etlHndl.Change(pl.finalName, txOffloadDisabledMap); err != nil {
						vxLanOvrlyLogger.Debugf("failed to disable tx offloads on %s in %s: %v", pl.finalName, netNS, err)
					}
				}
				if err := netlink.LinkSetUp(podLink); err != nil {
					return fmt.Errorf("failed to set %q up in %s: %w", pl.finalName, netNS, err)
				}
				if pl.ipNet != nil {
					if err := netlink.AddrAdd(podLink, &netlink.Addr{IPNet: pl.ipNet}); err != nil && !errors.Is(err, unix.EEXIST) {
						return fmt.Errorf("failed to add IP %v to %q: %w", pl.ipNet, pl.finalName, err)
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Always requestSync so a recreated pod on the same node learns if its peer
	// is already administratively down (cannot loop because SetWireCarrier
	// replies with RequestSync=false).
	for _, l := range toRegister {
		registerLink(l, true)
	}

	return nil
}

func registerLink(l *Link, requestSync bool) {
	key := linkKey{topoNs: l.TopoNs, linkUID: l.LinkUID}
	activeLinks.mu.Lock()
	old := activeLinks.links[key]
	activeLinks.links[key] = l
	activeLinks.mu.Unlock()

	if old != nil {
		stopCarrier(old)
	}
	startCarrier(l, requestSync)
}

// ensureHostVxlan ensures the host-side VXLAN device exists with the requested VNI
// and remote peer IP, has IPv6 disabled, is UP, and has its MTU configured
// (best-effort if larger than underlay MTU minus VXLAN overhead).
func ensureHostVxlan(name string, parentIndex int, peerIP net.IP, vni, requestedMTU, txqLen int) (netlink.Link, bool, error) {
	existing, err := netlink.LinkByName(name)
	if err == nil {
		if vx, ok := existing.(*netlink.Vxlan); ok && vx.VxlanId == vni && vx.Group.Equal(peerIP) && vx.VtepDevIndex == parentIndex {
			disableIPv6(name)
			if err := netlink.LinkSetUp(vx); err != nil {
				return nil, false, fmt.Errorf("failed to set existing vxlan %s up: %w", name, err)
			}
			return vx, false, nil
		}
		if err := netlink.LinkDel(existing); err != nil {
			return nil, false, fmt.Errorf("failed to delete mismatched vxlan %s: %w", name, err)
		}
	}

	vxlanconf := &netlink.Vxlan{
		LinkAttrs: netlink.LinkAttrs{
			Name:   name,
			TxQLen: txqLen,
		},
		VxlanId:      vni,
		VtepDevIndex: parentIndex,
		Group:        peerIP,
		Port:         4789,
		Learning:     true,
		L2miss:       true,
		L3miss:       true,
	}
	if err := netlink.LinkAdd(vxlanconf); err != nil {
		return nil, false, fmt.Errorf("failed to add vxlan %s: %w", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil, false, fmt.Errorf("failed to look up vxlan %s: %w", name, err)
	}
	if requestedMTU > 0 {
		// The kernel caps a VXLAN device's MTU at the underlay MTU minus
		// encapsulation overhead (~50B), so a large requested MTU may fail;
		// keep the link up at its kernel default MTU when it does not fit.
		if err := netlink.LinkSetMTU(link, requestedMTU); err != nil {
			vxLanOvrlyLogger.Warnf("failed to set MTU %d on vxlan %s (keeping %d): %v", requestedMTU, name, link.Attrs().MTU, err)
		} else if refreshed, err := netlink.LinkByName(name); err == nil {
			link = refreshed
		}
	}
	disableIPv6(name)
	if err := netlink.LinkSetUp(link); err != nil {
		_ = netlink.LinkDel(link)
		return nil, false, fmt.Errorf("failed to set vxlan %s up: %w", name, err)
	}
	return link, true, nil
}

// ensureTCBidirectionalRedirect attaches clsact + matchall mirred egress redirect
// filters in both directions between a and b.
func ensureTCBidirectionalRedirect(a, b netlink.Link, aFresh, bFresh bool) error {
	if err := ensureTCRedirect(a, b, aFresh); err != nil {
		return err
	}
	return ensureTCRedirect(b, a, bFresh)
}

func listIngressFilters(link netlink.Link) ([]netlink.Filter, error) {
	const maxAttempts = 5
	var lastErr error
	for range maxAttempts {
		filters, err := netlink.FilterList(link, netlink.HANDLE_MIN_INGRESS)
		if err == nil {
			return filters, nil
		}
		if !errors.Is(err, netlink.ErrDumpInterrupted) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

func ensureTCRedirect(src, dst netlink.Link, fresh bool) error {
	qdisc := &netlink.GenericQdisc{
		QdiscAttrs: netlink.QdiscAttrs{
			LinkIndex: src.Attrs().Index,
			Handle:    netlink.MakeHandle(0xffff, 0),
			Parent:    netlink.HANDLE_CLSACT,
		},
		QdiscType: "clsact",
	}
	filter := &netlink.MatchAll{
		FilterAttrs: netlink.FilterAttrs{
			LinkIndex: src.Attrs().Index,
			Parent:    netlink.HANDLE_MIN_INGRESS,
			Handle:    1,
			Priority:  1,
			Protocol:  unix.ETH_P_ALL,
		},
		Actions: []netlink.Action{
			&netlink.MirredAction{
				ActionAttrs:  netlink.ActionAttrs{Action: netlink.TC_ACT_STOLEN},
				MirredAction: netlink.TCA_EGRESS_REDIR,
				Ifindex:      dst.Attrs().Index,
			},
		},
	}

	// Fast path for freshly created devices: skip FilterList dump.
	if fresh {
		if err := netlink.QdiscAdd(qdisc); err == nil {
			if err := netlink.FilterAdd(filter); err == nil {
				return nil
			}
		}
	}

	if err := netlink.QdiscReplace(qdisc); err != nil {
		return fmt.Errorf("clsact qdisc on %s: %w", src.Attrs().Name, err)
	}

	// cls_matchall does not support in-place FilterReplace (returns EEXIST).
	// Scan all existing ingress filters: keep a single matching redirect to dst
	// and delete any stale or duplicate filters.
	existing, err := listIngressFilters(src)
	if err != nil {
		return fmt.Errorf("listing ingress filters on %s: %w", src.Attrs().Name, err)
	}
	matched := false
	for _, f := range existing {
		if !matched {
			if ma, ok := f.(*netlink.MatchAll); ok && len(ma.Actions) == 1 {
				if mir, ok := ma.Actions[0].(*netlink.MirredAction); ok &&
					mir.MirredAction == netlink.TCA_EGRESS_REDIR &&
					mir.Ifindex == dst.Attrs().Index {
					matched = true
					continue
				}
			}
		}
		if err := netlink.FilterDel(f); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("deleting stale ingress filter on %s: %w", src.Attrs().Name, err)
		}
	}
	if matched {
		return nil
	}

	if err := netlink.FilterAdd(filter); err != nil {
		return fmt.Errorf("matchall mirred filter %s -> %s: %w", src.Attrs().Name, dst.Attrs().Name, err)
	}
	return nil
}

// RemoveLink tears down a single VXLAN link (stops its carrier watcher if
// registered and deletes its deterministic host-side veth and vxlan interfaces
// even on an activeLinks cache miss, e.g. after a daemon restart).
func RemoveLink(topoNs, podName string, linkUID int64) {
	key := linkKey{topoNs: topoNs, linkUID: linkUID}
	activeLinks.mu.Lock()
	l, ok := activeLinks.links[key]
	if ok {
		delete(activeLinks.links, key)
	}
	activeLinks.mu.Unlock()
	if ok && l != nil {
		stopCarrier(l)
		deleteHostLink(l.HostVethName)
		deleteHostLink(l.HostVxName)
		return
	}
	if podName != "" {
		vxhName, vxName := HostIntfNames(topoNs, podName, linkUID)
		deleteHostLink(vxhName)
		deleteHostLink(vxName)
	}
}

// DeletePodLinks stops carrier watchers and deletes host-side interfaces for all
// registered VXLAN links belonging to (topoNs, podName).
func DeletePodLinks(topoNs, podName string) {
	var removed []*Link
	activeLinks.mu.Lock()
	for k, l := range activeLinks.links {
		if l.TopoNs == topoNs && l.PodName == podName {
			removed = append(removed, l)
			delete(activeLinks.links, k)
		}
	}
	activeLinks.mu.Unlock()

	for _, l := range removed {
		stopCarrier(l)
		deleteHostLink(l.HostVethName)
		deleteHostLink(l.HostVxName)
	}
}

// CleanupRemovedPodLinks removes any registered VXLAN links for (topoNs, podName, netNS)
// whose LinkUID is not in desiredUIDs.
func CleanupRemovedPodLinks(topoNs, podName, netNS string, desiredUIDs map[int64]bool) {
	var removed []*Link
	activeLinks.mu.Lock()
	for k, l := range activeLinks.links {
		if l.TopoNs == topoNs && l.PodName == podName && l.NetNS == netNS && !desiredUIDs[l.LinkUID] {
			removed = append(removed, l)
			delete(activeLinks.links, k)
		}
	}
	activeLinks.mu.Unlock()

	for _, l := range removed {
		vxLanOvrlyLogger.Infof("Removing hot-deleted VXLAN link (UID %d, pod %s, intf %s)", l.LinkUID, l.PodName, l.IntfName)
		stopCarrier(l)
		deleteHostLink(l.HostVethName)
		deleteHostLink(l.HostVxName)
	}
}

func deleteHostLink(name string) {
	if name == "" {
		return
	}
	if l, err := netlink.LinkByName(name); err == nil {
		_ = netlink.LinkDel(l)
	}
}

// CreateOrUpdate creates or updates a legacy bare VXLAN interface on the node
// for the Remote.Update RPC.
func CreateOrUpdate(v *mpb.RemotePod) (bool, error) {
	parentIF, err := resolveParentIF(v.NodeIntf)
	if err != nil {
		return false, err
	}

	var ipNet *net.IPNet
	if v.IntfIp != "" {
		ipAddr, ipSubnet, err := net.ParseCIDR(v.IntfIp)
		if err != nil {
			return false, fmt.Errorf(" MESHNETD: Error parsing CIDR %s: %s", v.IntfIp, err)
		}
		ipNet = &net.IPNet{
			IP:   ipAddr,
			Mask: ipSubnet.Mask,
		}
	}

	vxlan := VxLan{
		ParentIF: parentIF.Attrs().Name,
		IPAddr:   net.ParseIP(v.PeerVtep),
		ID:       int(v.Vni),
	}

	link := getLinkFromNS(v.NetNs, v.IntfName)
	vxlanLink, ok := link.(*netlink.Vxlan)
	created := false
	if ok {
		if !(vxlanLink.VxlanId == vxlan.ID && vxlanLink.Group.Equal(vxlan.IPAddr)) {
			if err = removeLink(v.NetNs, v.IntfName); err != nil {
				return false, fmt.Errorf(" MESHNETD: Error when removing an old Vxlan interface: %s", err)
			}
			if err = makeVxLan(v.NetNs, v.IntfName, ipNet, vxlan); err != nil {
				return false, fmt.Errorf(" MESHNETD: Error when re-creating a Vxlan interface: %s", err)
			}
			created = true
		}
	} else {
		if link != nil {
			if err = removeLink(v.NetNs, v.IntfName); err != nil {
				return false, fmt.Errorf(" MESHNETD: Error when removing an old non-Vxlan interface: %s", err)
			}
		}
		if err = makeVxLan(v.NetNs, v.IntfName, ipNet, vxlan); err != nil {
			return false, err
		}
		created = true
	}

	if created {
		if podNs, err := ns.GetNS(v.NetNs); err == nil {
			_ = podNs.Do(func(_ ns.NetNS) error {
				if link, err := netlink.LinkByName(v.IntfName); err == nil {
					txqLen := wireutil.GetLinkTxQLen()
					if err := netlink.LinkSetTxQLen(link, txqLen); err != nil {
						vxLanOvrlyLogger.Warnf("failed to set txqueuelen %d on %s inside %s: %v", txqLen, v.IntfName, v.NetNs, err)
					}
				}
				return nil
			})
			podNs.Close()
		}
	}

	return created, nil
}

// makeVxLan creates a VXLAN interface on the host and moves it into the container network namespace.
func makeVxLan(nsName, linkName string, ipNet *net.IPNet, vxlan VxLan) error {
	parentIF, err := netlink.LinkByName(vxlan.ParentIF)
	if err != nil {
		return fmt.Errorf("failed to get parent interface %s: %w", vxlan.ParentIF, err)
	}

	tempLinkName := fmt.Sprintf("vx-%08x", rand.Uint32())

	vxlanconf := &netlink.Vxlan{
		LinkAttrs: netlink.LinkAttrs{
			Name:   tempLinkName,
			TxQLen: 1000,
		},
		VxlanId:      vxlan.ID,
		VtepDevIndex: parentIF.Attrs().Index,
		Group:        vxlan.IPAddr,
		Port:         4789,
		Learning:     true,
		L2miss:       true,
		L3miss:       true,
	}

	if err := netlink.LinkAdd(vxlanconf); err != nil {
		return fmt.Errorf("failed to add vxlan %s: %w", tempLinkName, err)
	}

	link, err := netlink.LinkByName(tempLinkName)
	if err != nil {
		return fmt.Errorf("cannot get %s: %w", tempLinkName, err)
	}

	vethNs, err := ns.GetNS(nsName)
	if err != nil {
		_ = netlink.LinkDel(link)
		return fmt.Errorf("failed to get netns %s: %w", nsName, err)
	}
	defer vethNs.Close()

	if err := netlink.LinkSetNsFd(link, int(vethNs.Fd())); err != nil {
		_ = netlink.LinkDel(link)
		return fmt.Errorf("failed to move link %s to netns: %w", tempLinkName, err)
	}

	return vethNs.Do(func(_ ns.NetNS) error {
		podLink, err := netlink.LinkByName(tempLinkName)
		if err != nil {
			return fmt.Errorf("failed to lookup %q in netns: %w", tempLinkName, err)
		}

		if linkName != tempLinkName {
			if err := netlink.LinkSetName(podLink, linkName); err != nil {
				return fmt.Errorf("failed to rename link %s -> %s: %w", tempLinkName, linkName, err)
			}
		}

		if err := netlink.LinkSetUp(podLink); err != nil {
			return fmt.Errorf("failed to set %q up: %w", linkName, err)
		}

		if ipNet != nil {
			addr := &netlink.Addr{IPNet: ipNet}
			if err := netlink.AddrAdd(podLink, addr); err != nil {
				return fmt.Errorf("failed to add IP addr %v to %q: %w", addr, linkName, err)
			}
		}

		return nil
	})
}

// removeLink deletes an interface by name inside the specified network namespace.
func removeLink(nsName, linkName string) error {
	vethNs, err := ns.GetNS(nsName)
	if err != nil {
		return err
	}
	defer vethNs.Close()
	return vethNs.Do(func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(linkName)
		if err != nil {
			return err
		}
		return netlink.LinkDel(link)
	})
}

// getLinkFromNS retrieves netlink.Link from NetNS
func getLinkFromNS(nsName string, linkName string) netlink.Link {
	vethNs, err := ns.GetNS(nsName)
	if err != nil {
		return nil
	}
	defer vethNs.Close()
	var result netlink.Link
	err = vethNs.Do(func(_ ns.NetNS) error {
		var err error
		result, err = netlink.LinkByName(linkName)
		return err
	})
	if err != nil {
		vxLanOvrlyLogger.Warnf("failed to get link: %s", linkName)
	}

	return result
}

// getSource uses netlink to query the IP and LinkName of the interface with default route.
func getSource() (string, string, error) {
	r, err := netlink.RouteGet(net.IPv4(1, 1, 1, 1))
	if (err != nil) && len(r) < 1 {
		return "", "", fmt.Errorf(" MESHNETD: Error getting default route: %s\n%+v", err, r)
	}
	srcIP := r[0].Src.String()

	link, err := netlink.LinkByIndex(r[0].LinkIndex)
	if err != nil {
		return "", "", fmt.Errorf(" MESHNETD: Error looking up link by its index: %s", err)
	}
	srcIntf := link.Attrs().Name
	return srcIP, srcIntf, nil
}

func vxlanDifferent(l1 *netlink.Vxlan, l2 VxLan) bool {
	if l1.VxlanId != l2.ID {
		return false
	}
	if !l1.Group.Equal(l2.IPAddr) {
		return false
	}
	return true
}
