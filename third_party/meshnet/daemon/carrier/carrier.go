// Package carrier lifts the administrative state (IFF_UP) of local pod
// interfaces to peer meshnet daemons via Remote.SetWireCarrier so cross-node
// links (both gRPC wires and VXLAN) get veth-like carrier semantics.
package carrier

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"
)

const (
	defaultRPCTimeout     = 5 * time.Second
	defaultInitialBackoff = 100 * time.Millisecond
	defaultMaxBackoff     = 5 * time.Second
)

// SendFunc sends a WireCarrier RPC to peerIP and reports whether the peer
// applied it.
type SendFunc func(ctx context.Context, peerIP string, req *mpb.WireCarrier) (bool, error)

// WatchFunc subscribes to admin-state changes in nsPath.
type WatchFunc func(nsPath string, onChange wireutil.AdminStateFunc) (func(), error)

// Endpoint describes one local link end whose admin state is lifted to a peer
// daemon.
type Endpoint struct {
	NetNS    string
	PodName  string
	IntfName string
	// StopC, if non-nil, stops the pusher when closed.
	StopC <-chan struct{}
	// BuildRequest returns the request and peer IP to send, or ready=false
	// when the link is not yet ready and should be retried with backoff.
	BuildRequest func(adminUp, requestSync bool) (req *mpb.WireCarrier, peerIP string, ready bool)
}

// Config configures a Registry. Zero-value fields use production defaults.
type Config struct {
	Send           SendFunc
	Watch          WatchFunc
	InitialBackoff func() time.Duration
	MaxBackoff     func() time.Duration
	Logger         func() *log.Entry
}

// Registry manages per-netns admin-state watches and coalescing carrier pushers.
type Registry struct {
	cfg Config

	mu      sync.Mutex
	watches map[string]*nsWatch // by netns path
	wg      sync.WaitGroup
}

// NewRegistry creates a new carrier Registry.
func NewRegistry(cfg Config) *Registry {
	return &Registry{
		cfg:     cfg,
		watches: map[string]*nsWatch{},
	}
}

func (r *Registry) send(ctx context.Context, peerIP string, req *mpb.WireCarrier) (bool, error) {
	if r.cfg.Send != nil {
		return r.cfg.Send(ctx, peerIP, req)
	}
	return SendWireCarrier(ctx, peerIP, req)
}

func (r *Registry) watch(nsPath string, onChange wireutil.AdminStateFunc) (func(), error) {
	if r.cfg.Watch != nil {
		return r.cfg.Watch(nsPath, onChange)
	}
	return wireutil.WatchAdminState(nsPath, onChange)
}

func (r *Registry) initialBackoff() time.Duration {
	if r.cfg.InitialBackoff != nil {
		if d := r.cfg.InitialBackoff(); d > 0 {
			return d
		}
	}
	return defaultInitialBackoff
}

func (r *Registry) maxBackoff() time.Duration {
	if r.cfg.MaxBackoff != nil {
		if d := r.cfg.MaxBackoff(); d > 0 {
			return d
		}
	}
	return defaultMaxBackoff
}

func (r *Registry) logger() *log.Entry {
	if r.cfg.Logger != nil {
		if l := r.cfg.Logger(); l != nil {
			return l
		}
	}
	return log.WithFields(log.Fields{"daemon": "meshnetd"})
}

// Pusher pushes the latest admin state of one local link end to its peer daemon.
type Pusher struct {
	reg    *Registry
	ep     Endpoint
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

// NewPusher allocates a Pusher for ep without starting its goroutine or netns
// watch. Callers can store the returned Pusher under their own lock before
// calling Registry.Run so a concurrent Stop cannot miss it.
func (r *Registry) NewPusher(ep Endpoint) *Pusher {
	return &Pusher{
		reg:    r,
		ep:     ep,
		notify: make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
}

// Run launches p's goroutine, registers its netns watch, and schedules an
// initial push. If Stop was already called on p, Run exits cleanly without
// leaking a goroutine or watch.
func (r *Registry) Run(p *Pusher, requestSync bool) {
	if p == nil {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		p.run()
	}()
	if p.isStopped() {
		return
	}
	if err := r.register(p); err != nil {
		r.logger().Warnf("[CARRIER] cannot watch admin state of %s@%s in %s; peer carrier will not follow it: %v",
			p.ep.PodName, p.ep.IntfName, p.ep.NetNS, err)
	}
	if p.isStopped() {
		r.unregister(p)
		return
	}
	p.Resend(requestSync)
}

// Start creates and starts a Pusher for ep, registering its netns watch.
// If requestSync is true, the peer is asked to send its current admin state back.
func (r *Registry) Start(ep Endpoint, requestSync bool) *Pusher {
	p := r.NewPusher(ep)
	r.Run(p, requestSync)
	return p
}

func (p *Pusher) isStopped() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

// Stop unregisters p from its netns watch and stops its pusher goroutine.
// It is idempotent and safe to call concurrently.
func (r *Registry) Stop(p *Pusher) {
	if p == nil {
		return
	}
	r.unregister(p)
	p.close()
}

// Wait blocks until all pushers started by r have exited.
func (r *Registry) Wait() {
	r.wg.Wait()
}

// Done returns a channel that is closed when the pusher goroutine exits.
func (p *Pusher) Done() <-chan struct{} {
	return p.done
}

func (p *Pusher) kick() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *Pusher) setAdmin(up bool) {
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

// Resend schedules the current admin state to be sent again. If requestSync is
// true, the peer is also asked to send its state back.
func (p *Pusher) Resend(requestSync bool) {
	p.mu.Lock()
	p.dirty = true
	if requestSync {
		p.requestSync = true
	}
	p.mu.Unlock()
	p.kick()
}

func (p *Pusher) close() {
	p.stopOnce.Do(func() { close(p.stop) })
}

func (p *Pusher) next() (*mpb.WireCarrier, string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.dirty || !p.known {
		return nil, "", false
	}
	req, peerIP, ready := p.ep.BuildRequest(p.adminUp, p.requestSync)
	if !ready {
		return nil, "", true
	}
	p.dirty = false
	p.requestSync = false
	return req, peerIP, true
}

func (p *Pusher) retry(req *mpb.WireCarrier) {
	p.mu.Lock()
	p.dirty = true
	if req != nil && req.RequestSync {
		p.requestSync = true
	}
	p.mu.Unlock()
}

func (p *Pusher) run() {
	defer close(p.done)
	backoff := p.reg.initialBackoff()
	for {
		select {
		case <-p.stop:
			return
		case <-p.ep.StopC:
			return
		case <-p.notify:
		}
		for {
			req, peerIP, pending := p.next()
			if !pending {
				backoff = p.reg.initialBackoff()
				break
			}
			if req != nil {
				ctx, cancel := context.WithTimeout(context.Background(), defaultRPCTimeout)
				applied, err := p.reg.send(ctx, peerIP, req)
				cancel()
				if status.Code(err) == codes.Unimplemented {
					p.reg.logger().Warnf("[CARRIER] peer %s does not support SetWireCarrier; carrier of link %d will not follow %s@%s",
						peerIP, req.LinkUid, p.ep.PodName, p.ep.IntfName)
					return
				}
				if err == nil && applied {
					p.reg.logger().Infof("[CARRIER] sent admin up=%t of %s@%s (link %d) to peer %s",
						req.PeerAdminUp, p.ep.PodName, p.ep.IntfName, req.LinkUid, peerIP)
					backoff = p.reg.initialBackoff()
					continue
				}
				p.reg.logger().Debugf("[CARRIER] peer %s did not apply admin up=%t for link %d (err: %v), retrying in %v",
					peerIP, req.PeerAdminUp, req.LinkUid, err, backoff)
				p.retry(req)
			}
			select {
			case <-p.stop:
				return
			case <-p.ep.StopC:
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if maxB := p.reg.maxBackoff(); backoff > maxB {
				backoff = maxB
			}
		}
	}
}

type nsWatch struct {
	stop    func()
	pushers map[*Pusher]struct{}
	adminUp map[string]bool // last observed admin state by interface name
}

func (r *Registry) onAdminChange(netNS, ifName string, adminUp bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	nw, ok := r.watches[netNS]
	if !ok {
		return
	}
	nw.adminUp[ifName] = adminUp
	for p := range nw.pushers {
		if p.ep.IntfName == ifName {
			p.setAdmin(adminUp)
		}
	}
}

func (r *Registry) register(p *Pusher) error {
	netNS := p.ep.NetNS
	r.mu.Lock()
	if nw, ok := r.watches[netNS]; ok {
		nw.pushers[p] = struct{}{}
		up, known := nw.adminUp[p.ep.IntfName]
		r.mu.Unlock()
		if known {
			p.setAdmin(up)
		}
		return nil
	}
	nw := &nsWatch{
		pushers: map[*Pusher]struct{}{p: {}},
		adminUp: map[string]bool{},
	}
	r.watches[netNS] = nw
	r.mu.Unlock()

	// The watch reports existing interfaces from its own goroutine, which
	// calls onAdminChange and so needs r.mu; do not hold it here.
	stop, err := r.watch(netNS, func(ifName string, adminUp bool) {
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
	if r.watches[netNS] != nw || len(nw.pushers) == 0 {
		go stop()
		return nil
	}
	nw.stop = stop
	return nil
}

func (r *Registry) unregister(p *Pusher) {
	r.mu.Lock()
	defer r.mu.Unlock()
	nw, ok := r.watches[p.ep.NetNS]
	if !ok {
		return
	}
	if _, ok := nw.pushers[p]; !ok {
		return
	}
	delete(nw.pushers, p)
	if len(nw.pushers) > 0 {
		return
	}
	delete(r.watches, p.ep.NetNS)
	if nw.stop != nil {
		// stop waits for the watch goroutine, which may be waiting for
		// r.mu in onAdminChange.
		go nw.stop()
	}
}

// remoteConns caches gRPC client connections to peer meshnet daemons by address.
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

// SendWireCarrier sends req to the peer meshnet daemon at peerIP using a cached
// gRPC client connection.
func SendWireCarrier(ctx context.Context, peerIP string, req *mpb.WireCarrier) (bool, error) {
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
