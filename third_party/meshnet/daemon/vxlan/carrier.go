package vxlan

// This file gives cross-node VXLAN links the carrier semantics of a veth pair:
// an end of a link has carrier (IFF_LOWER_UP) only while the peer's pod-side
// interface is administratively up (IFF_UP).
//
// Each VXLAN link is plumbed as a veth pair between the pod netns and the host
// netns (ethX <-> mnvh-<hash>), wired via tc mirred to a host-side VXLAN device
// (mnvx-<hash>). Local admin-state watching and coalesced SetWireCarrier pushes
// are handled by the shared daemon/carrier registry; on receipt, SetWireCarrier
// toggles IFF_UP on mnvh-<hash> in the host netns.

import (
	"context"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/vishvananda/netlink"

	"github.com/openconfig/kne/third_party/meshnet/daemon/carrier"
	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"
)

// Hooks replaced by tests.
var (
	sendWireCarrier       = carrier.SendWireCarrier
	setHostVethCarrier    = setHostVethUp
	watchAdminState       = wireutil.WatchAdminState
	carrierInitialBackoff = 100 * time.Millisecond
	carrierMaxBackoff     = 5 * time.Second
)

func newCarrierRegistry() *carrier.Registry {
	return carrier.NewRegistry(carrier.Config{
		Send: func(ctx context.Context, peerIP string, req *mpb.WireCarrier) (bool, error) {
			return sendWireCarrier(ctx, peerIP, req)
		},
		Watch: func(nsPath string, onChange wireutil.AdminStateFunc) (func(), error) {
			return watchAdminState(nsPath, onChange)
		},
		InitialBackoff: func() time.Duration { return carrierInitialBackoff },
		MaxBackoff:     func() time.Duration { return carrierMaxBackoff },
		Logger:         func() *log.Entry { return vxLanOvrlyLogger },
	})
}

var carriers = newCarrierRegistry()

func (l *Link) carrierPusher() *carrier.Pusher {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.carrier
}

func startCarrier(l *Link, requestSync bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.carrier != nil || l.carrierStopped {
		l.mu.Unlock()
		return
	}
	p := carriers.NewPusher(carrier.Endpoint{
		NetNS:    l.NetNS,
		PodName:  l.PodName,
		IntfName: l.IntfName,
		BuildRequest: func(adminUp, reqSync bool) (*mpb.WireCarrier, string, bool) {
			if l.PeerNodeIP == "" {
				return nil, "", false
			}
			return &mpb.WireCarrier{
				WireIfId:    0, // 0 identifies VXLAN (lookup by TopoNs + LinkUid)
				LinkUid:     l.LinkUID,
				TopoNs:      l.TopoNs,
				PeerAdminUp: adminUp,
				RequestSync: reqSync,
			}, l.PeerNodeIP, true
		},
	})
	l.carrier = p
	l.mu.Unlock()

	carriers.Run(p, requestSync)
}

func stopCarrier(l *Link) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.carrierStopped = true
	p := l.carrier
	l.mu.Unlock()
	carriers.Stop(p)
}

// SetWireCarrier applies the admin state of the peer's end of a VXLAN link by
// toggling admin state on the local host-side veth, which drives carrier
// (IFF_LOWER_UP) on the pod-side veth. It reports whether the link was found.
func SetWireCarrier(req *mpb.WireCarrier) (bool, error) {
	key := linkKey{topoNs: req.GetTopoNs(), linkUID: req.GetLinkUid()}
	activeLinks.mu.Lock()
	l, ok := activeLinks.links[key]
	activeLinks.mu.Unlock()

	if !ok || l == nil {
		vxLanOvrlyLogger.Debugf("[CARRIER] SetWireCarrier: no local VXLAN link %d in %q", req.GetLinkUid(), req.GetTopoNs())
		return false, nil
	}
	if err := setHostVethCarrier(l.HostVethName, req.GetPeerAdminUp()); err != nil {
		return false, fmt.Errorf("setting carrier of %s@%s via %s: %w", l.PodName, l.IntfName, l.HostVethName, err)
	}
	vxLanOvrlyLogger.Infof("[CARRIER] set carrier of %s@%s (link %d, vxh=%s) to %t",
		l.PodName, l.IntfName, l.LinkUID, l.HostVethName, req.GetPeerAdminUp())
	if req.GetRequestSync() {
		if p := l.carrierPusher(); p != nil {
			p.Resend(false)
		}
	}
	return true, nil
}

func setHostVethUp(hostVethName string, up bool) error {
	l, err := netlink.LinkByName(hostVethName)
	if err != nil {
		return err
	}
	if up {
		return netlink.LinkSetUp(l)
	}
	return netlink.LinkSetDown(l)
}
