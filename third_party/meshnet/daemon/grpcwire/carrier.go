package grpcwire

// This file gives grpc-wires the carrier semantics of a veth pair: an end of
// a wire has carrier (IFF_LOWER_UP) only while the other end is
// administratively up (IFF_UP). Same-node links are veth pairs and get this
// from the kernel. A grpc-wire is a TAP device at each end, and a TAP device
// has carrier whenever its file descriptor is attached, so the daemon lifts
// the admin state of each end to the peer daemon, which applies it to its own
// TAP with TUNSETCARRIER.

import (
	"context"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/openconfig/kne/third_party/meshnet/daemon/carrier"
	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"
)

// Hooks replaced by tests.
var (
	sendWireCarrier       = carrier.SendWireCarrier
	setTAPCarrier         = wireutil.SetTAPCarrier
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
		Logger:         func() *log.Entry { return grpcOvrlyLogger },
	})
}

var carriers = newCarrierRegistry()

// carrierPusher returns the wire's carrier pusher, or nil if it has none.
func (wire *GRPCWire) carrierPusher() *carrier.Pusher {
	wire.mu.Lock()
	defer wire.mu.Unlock()
	return wire.carrier
}

// startCarrier starts lifting the admin state of the wire's local end to the
// peer. If requestSync is set, the peer is asked to send its state back.
func startCarrier(wire *GRPCWire, requestSync bool) {
	if wire == nil {
		return
	}
	wire.mu.Lock()
	if wire.carrier != nil {
		wire.mu.Unlock()
		return
	}
	ep := carrier.Endpoint{
		NetNS:    wire.LocalPodNetNS,
		PodName:  wire.LocalPodName,
		IntfName: wire.LocalPodIfaceName,
		StopC:    wire.StopC,
		BuildRequest: func(adminUp, reqSync bool) (*mpb.WireCarrier, string, bool) {
			wire.mu.Lock()
			defer wire.mu.Unlock()
			if !wire.IsReady || wire.WireIfaceIDOnPeerNode <= 0 || wire.PeerNodeIP == "" {
				return nil, "", false
			}
			return &mpb.WireCarrier{
				WireIfId:    wire.WireIfaceIDOnPeerNode,
				LinkUid:     int64(wire.UID),
				TopoNs:      wire.TopoNamespace,
				PeerAdminUp: adminUp,
				RequestSync: reqSync,
			}, wire.PeerNodeIP, true
		},
	}
	wire.mu.Unlock()

	p := carriers.Start(ep, requestSync)
	wire.mu.Lock()
	if wire.carrier != nil {
		wire.mu.Unlock()
		carriers.Stop(p)
		return
	}
	wire.carrier = p
	wire.mu.Unlock()
}

// stopCarrier stops lifting the admin state of the wire. It is idempotent and
// does not take wires.mu, so it may be called with it held.
func stopCarrier(wire *GRPCWire) {
	if wire == nil {
		return
	}
	carriers.Stop(wire.carrierPusher())
}

// SetWireCarrier applies the admin state of the peer's end of a wire as the
// carrier of the local end. It reports whether the wire was found.
func SetWireCarrier(req *mpb.WireCarrier) (bool, error) {
	wires.mu.Lock()
	var wire *GRPCWire
	for _, w := range wires.wires {
		if w.LocalNodeIfaceID == req.GetWireIfId() {
			wire = w
			break
		}
	}
	handle := wires.handles[req.GetWireIfId()]
	wires.mu.Unlock()

	if wire == nil || handle == nil {
		grpcOvrlyLogger.Debugf("[CARRIER] SetWireCarrier: no local wire with id %d (link %d)", req.GetWireIfId(), req.GetLinkUid())
		return false, nil
	}
	if int64(wire.UID) != req.GetLinkUid() || (req.GetTopoNs() != "" && wire.TopoNamespace != "" && wire.TopoNamespace != req.GetTopoNs()) {
		grpcOvrlyLogger.Warnf("[CARRIER] SetWireCarrier: wire id %d belongs to link %d in %q, not link %d in %q",
			req.GetWireIfId(), wire.UID, wire.TopoNamespace, req.GetLinkUid(), req.GetTopoNs())
		return false, nil
	}
	if err := setTAPCarrier(handle, req.GetPeerAdminUp()); err != nil {
		return false, fmt.Errorf("setting carrier of %s@%s: %w", wire.LocalPodName, wire.LocalPodIfaceName, err)
	}
	grpcOvrlyLogger.Infof("[CARRIER] set carrier of %s@%s (link %d) to %t", wire.LocalPodName, wire.LocalPodIfaceName, wire.UID, req.GetPeerAdminUp())
	if req.GetRequestSync() {
		if p := wire.carrierPusher(); p != nil {
			p.Resend(false)
		}
	}
	return true, nil
}
