package vxlan

// This file gives cross-node VXLAN links the carrier semantics of a veth pair:
// an end of a link has carrier (IFF_LOWER_UP) only while the peer's pod-side
// interface is administratively up (IFF_UP).
//
// Each VXLAN link is plumbed as a veth pair between the pod netns and the host
// netns (ethX <-> vxh-<hash>), wired via tc mirred to a host-side VXLAN device
// (vx-<hash>). Each daemon watches the admin state of the pod-side interfaces
// in each pod netns (one netlink subscription per netns) and pushes changes to
// the peer daemon via Remote.SetWireCarrier (with WireIfId == 0, keyed by
// TopoNs + LinkUid). The peer daemon toggles IFF_UP on its host-side veth
// (vxh-<hash>), which gives the peer pod's ethX true kernel carrier state
// without touching the peer pod's own admin state.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"
)

// Hooks replaced by tests.
var (
	sendWireCarrier    = grpcSendWireCarrier
	setHostVethCarrier = setHostVethUp
	watchAdminState    = wireutil.WatchAdminState
)

const carrierRPCTimeout = 5 * time.Second

var (
	carrierInitialBackoff = 100 * time.Millisecond
	carrierMaxBackoff     = 5 * time.Second
	activePushers         sync.WaitGroup
)

// carrierPusher pushes the admin state of the local end of a VXLAN link to the
// peer daemon.
type carrierPusher struct {
	link   *Link
	notify chan struct{} // capacity 1; signals that state may need sending

	mu          sync.Mutex
	known       bool // adminUp has been observed
	adminUp     bool
	dirty       bool // the peer may not have the latest state
	requestSync bool // ask the peer to send its state back

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

func newCarrierPusher(link *Link) *carrierPusher {
	return &carrierPusher{
		link:   link,
		notify: make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
}

func (p *carrierPusher) kick() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *carrierPusher) setAdmin(up bool) {
	p.mu.Lock()
	changed := !p.known || p.adminUp != up
	p.known = true
	p.adminUp = up
	if changed {
		p.dirty = true
	}
	p.mu.Unlock()
	if changed {
		p.kick()
	}
}

func (p *carrierPusher) resend(requestSync bool) {
	p.mu.Lock()
	p.dirty = true
	if requestSync {
		p.requestSync = true
	}
	p.mu.Unlock()
	p.kick()
}

func (p *carrierPusher) close() {
	p.stopOnce.Do(func() { close(p.stop) })
}

func (p *carrierPusher) next() (*mpb.WireCarrier, string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.dirty || !p.known {
		return nil, "", false
	}
	l := p.link
	if l.PeerNodeIP == "" {
		return nil, "", true
	}
	req := &mpb.WireCarrier{
		WireIfId:    0, // 0 identifies VXLAN (lookup by TopoNs + LinkUid)
		LinkUid:     l.LinkUID,
		TopoNs:      l.TopoNs,
		PeerAdminUp: p.adminUp,
		RequestSync: p.requestSync,
	}
	p.dirty = false
	p.requestSync = false
	return req, l.PeerNodeIP, true
}

func (p *carrierPusher) retry(req *mpb.WireCarrier) {
	p.mu.Lock()
	p.dirty = true
	if req != nil && req.RequestSync {
		p.requestSync = true
	}
	p.mu.Unlock()
}

func (p *carrierPusher) run() {
	defer close(p.done)
	l := p.link
	backoff := carrierInitialBackoff
	for {
		select {
		case <-p.stop:
			return
		case <-p.notify:
		}
		for {
			req, peerIP, pending := p.next()
			if !pending {
				backoff = carrierInitialBackoff
				break
			}
			if req != nil {
				ctx, cancel := context.WithTimeout(context.Background(), carrierRPCTimeout)
				applied, err := sendWireCarrier(ctx, peerIP, req)
				cancel()
				if status.Code(err) == codes.Unimplemented {
					vxLanOvrlyLogger.Warnf("[CARRIER] peer %s does not support SetWireCarrier; carrier of link %d will not follow %s@%s",
						peerIP, req.LinkUid, l.PodName, l.IntfName)
					return
				}
				if err == nil && applied {
					vxLanOvrlyLogger.Infof("[CARRIER] sent admin up=%t of %s@%s (link %d) to peer %s",
						req.PeerAdminUp, l.PodName, l.IntfName, req.LinkUid, peerIP)
					backoff = carrierInitialBackoff
					continue
				}
				vxLanOvrlyLogger.Debugf("[CARRIER] peer %s did not apply admin up=%t for link %d (err: %v), retrying in %v",
					peerIP, req.PeerAdminUp, req.LinkUid, err, backoff)
				p.retry(req)
			}
			select {
			case <-p.stop:
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > carrierMaxBackoff {
				backoff = carrierMaxBackoff
			}
		}
	}
}

type nsWatch struct {
	stop    func()
	links   map[*Link]struct{}
	adminUp map[string]bool // last observed admin state by interface name
}

type carrierRegistry struct {
	mu      sync.Mutex
	watches map[string]*nsWatch // by netns path
}

var carriers = &carrierRegistry{watches: map[string]*nsWatch{}}

func (r *carrierRegistry) onAdminChange(netNS, ifName string, adminUp bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	nw, ok := r.watches[netNS]
	if !ok {
		return
	}
	nw.adminUp[ifName] = adminUp
	for l := range nw.links {
		if l.IntfName == ifName {
			if p := l.carrierPusher(); p != nil {
				p.setAdmin(adminUp)
			}
		}
	}
}

func (r *carrierRegistry) register(l *Link, p *carrierPusher) error {
	netNS := l.NetNS
	r.mu.Lock()
	if nw, ok := r.watches[netNS]; ok {
		nw.links[l] = struct{}{}
		up, known := nw.adminUp[l.IntfName]
		r.mu.Unlock()
		if known {
			p.setAdmin(up)
		}
		return nil
	}
	nw := &nsWatch{
		links:   map[*Link]struct{}{l: {}},
		adminUp: map[string]bool{},
	}
	r.watches[netNS] = nw
	r.mu.Unlock()

	stop, err := watchAdminState(netNS, func(ifName string, adminUp bool) {
		r.onAdminChange(netNS, ifName, adminUp)
	})

	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		if r.watches[netNS] == nw {
			delete(r.watches, netNS)
		}
		return err
	}
	if r.watches[netNS] != nw || len(nw.links) == 0 {
		go stop()
		return nil
	}
	nw.stop = stop
	return nil
}

func (r *carrierRegistry) unregister(l *Link) {
	r.mu.Lock()
	defer r.mu.Unlock()
	nw, ok := r.watches[l.NetNS]
	if !ok {
		return
	}
	if _, ok := nw.links[l]; !ok {
		return
	}
	delete(nw.links, l)
	if len(nw.links) > 0 {
		return
	}
	delete(r.watches, l.NetNS)
	if nw.stop != nil {
		go nw.stop()
	}
}

func (l *Link) carrierPusher() *carrierPusher {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.carrier
}

func startCarrier(l *Link, requestSync bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.carrier != nil {
		l.mu.Unlock()
		return
	}
	p := newCarrierPusher(l)
	l.carrier = p
	l.mu.Unlock()

	activePushers.Add(1)
	go func() {
		defer activePushers.Done()
		p.run()
	}()
	if err := carriers.register(l, p); err != nil {
		vxLanOvrlyLogger.Warnf("[CARRIER] cannot watch admin state of %s@%s in %s; peer carrier will not follow it: %v",
			l.PodName, l.IntfName, l.NetNS, err)
	}
	p.resend(requestSync)
}

func stopCarrier(l *Link) {
	if l == nil {
		return
	}
	carriers.unregister(l)
	if p := l.carrierPusher(); p != nil {
		p.close()
	}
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
			p.resend(false)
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

var remoteConns = struct {
	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
}{conns: map[string]*grpc.ClientConn{}}

func remoteConn(peerIP string) (*grpc.ClientConn, error) {
	url := strings.TrimSpace(fmt.Sprintf("%s:%d", peerIP, wireutil.GRPCDefaultPort))
	remoteConns.mu.Lock()
	defer remoteConns.mu.Unlock()
	if c, ok := remoteConns.conns[url]; ok {
		return c, nil
	}
	c, err := grpc.NewClient(url, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	remoteConns.conns[url] = c
	return c, nil
}

func grpcSendWireCarrier(ctx context.Context, peerIP string, req *mpb.WireCarrier) (bool, error) {
	conn, err := remoteConn(peerIP)
	if err != nil {
		return false, err
	}
	resp, err := mpb.NewRemoteClient(conn).SetWireCarrier(ctx, req)
	if err != nil {
		return false, err
	}
	return resp.GetResponse(), nil
}
