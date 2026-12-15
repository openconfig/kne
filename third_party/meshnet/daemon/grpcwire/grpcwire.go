// Package grpcwire provides gRPC overlay wire creation, TAP interface management,
// packet multiplexing, and CRD reconciliation for meshnet daemon.
package grpcwire

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/openconfig/gnmi/errlist"
	log "github.com/sirupsen/logrus"
	"github.com/vishvananda/netlink"

	"github.com/openconfig/kne/third_party/meshnet/daemon/carrier"
	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
)

var (
	grpcOvrlyLogger *log.Entry = log.WithFields(log.Fields{"daemon": "meshnetd", "overlay": "gRPC"})
	initLoggerOnce  sync.Once
)

// InitLogger initializes logrus logging for the gRPC overlay daemon.
func InitLogger() {
	initLoggerOnce.Do(func() {
		grpcOvrlyLogger = log.WithFields(log.Fields{"daemon": "meshnetd", "overlay": "gRPC"})
	})
}

var packetPool = sync.Pool{
	New: func() any {
		b := make([]byte, 65535)
		return &b
	},
}

const (
	// largeFrameLen is the largest untagged Ethernet frame at the default
	// 1500-byte MTU. Larger TAP reads are logged at debug verbosity.
	largeFrameLen = 1518
	// largeFrameLogInterval caps how often large frames are decoded and
	// logged, so the debug log cannot become a per-packet cost.
	largeFrameLogInterval = 10 * time.Second
)

var largeFrameLogLimiter = newLogLimiter(largeFrameLogInterval)

func init() {
	InitLogger()
}

type intfIndex struct {
	mu     sync.Mutex
	currId int64
}

/*
	In a given node a TAP interface connects a pod with the meshnet daemon hosted in the node. This meshnet

daemon provides the grpc-wire service to connect the local pod with the remote pod over grpc. IntfIndex provides
the sequentially increasing number which makes the name unique when added as suffix to the name.
*/
var indexGen intfIndex

// NextIndex generates a node-wide, monotonically increasing unique wire ID for TAP device handle indexing.
func NextIndex() int64 {
	indexGen.mu.Lock()
	defer indexGen.mu.Unlock()
	indexGen.currId++
	return indexGen.currId
}

type grpcWireOriginator int

func (g grpcWireOriginator) String() string {
	switch g {
	case HOST_CREATED_WIRE:
		return "host originated"
	case PEER_CREATED_WIRE:
		return "peer originated"
	}
	return "unknown originator"
}

const (
	HOST_CREATED_WIRE grpcWireOriginator = iota
	PEER_CREATED_WIRE
)

type GRPCWire struct {
	UID           int    // uid identify a particular link in a topology as per meshnet crd
	TopoNamespace string // K8s namespace this wire belongs to

	/* Node information */
	LocalNodeIfaceID   int64  // OS assigned interface ID of local node interface
	LocalNodeIfaceName string // name of local node interface

	/* Pod information : where this wire is terminating in this node */
	LocalPodIP        string // IP address of the local container who will consume packets over this wire.
	LocalPodName      string // Name the local pod who will consume packets over this wire.
	LocalPodIfaceName string // Name the interface which is inside the local pod who will consume packets over this wire. This is for debugging
	LocalPodNetNS     string

	Originator   grpcWireOriginator // create by local host or create on trigger from remote host. This is for debugging.
	OriginatorIP string             // IP address of the host created it. This is for debugging.

	stopOnce sync.Once

	mu                    sync.Mutex
	IsReady               bool            // Is this wire ready.
	WireIfaceIDOnPeerNode int64           // Peer end of the wire interface ID which is present in peer node
	PeerNodeIP            string          // Peer node IP
	StopC                 chan struct{}   // the channel to send stop signal to the receive thread.
	carrier               *carrier.Pusher // lifts the local end's admin state to the peer; see carrier.go.
	carrierStopped        bool            // set by stopCarrier so a racing startCarrier does not leak.
}

// CloseStopC safely closes the wire's StopC channel at most once.
func (wire *GRPCWire) CloseStopC() {
	wire.stopOnce.Do(func() {
		if wire.StopC != nil {
			close(wire.StopC)
		}
	})
}

type linkKey struct {
	namespace string
	linkUID   int
}

// CreateGWire constructs a new GRPCWire struct from the provided wire definition.
func CreateGWire(locIfIndex int, locIfNm string, stopC chan struct{}, wireDef *mpb.WireDef) *GRPCWire {
	if stopC == nil {
		stopC = make(chan struct{})
	}
	return &GRPCWire{
		UID: int(wireDef.LinkUid),

		LocalNodeIfaceID:   int64(locIfIndex),
		LocalNodeIfaceName: locIfNm,
		LocalPodIP:         wireDef.LocalPodIp,
		LocalPodIfaceName:  wireDef.IntfNameInPod,
		LocalPodName:       wireDef.LocalPodName,
		LocalPodNetNS:      wireDef.LocalPodNetNs,

		WireIfaceIDOnPeerNode: wireDef.WireIfIdOnPeerNode,
		PeerNodeIP:            wireDef.PeerNodeIp,

		IsReady:      true,
		Originator:   PEER_CREATED_WIRE,
		OriginatorIP: wireDef.PeerNodeIp,

		StopC:         stopC,
		TopoNamespace: wireDef.TopoNs,
	}

}

// update the wire with the given input and mark the wire ready
func (wire *GRPCWire) UpdateWire(peerIntfId int64, peerNodeIP string, stopC chan struct{}) {
	// The peer may have re-created its end, so send it the local admin state
	// again. This runs after wire.mu is released, since the pusher takes its
	// own lock before wire.mu.
	var p *carrier.Pusher
	defer func() {
		if p != nil {
			p.Resend(false)
		}
	}()
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if wire.StopC == nil {
		if stopC != nil {
			wire.StopC = stopC
		} else {
			wire.StopC = make(chan struct{})
		}
	}
	wire.WireIfaceIDOnPeerNode = peerIntfId
	if peerNodeIP != "" && wire.PeerNodeIP != peerNodeIP {
		if wire.PeerNodeIP != "" {
			streamMgr.ReleaseStream(wire.TopoNamespace, wire.PeerNodeIP)
		}
		wire.PeerNodeIP = peerNodeIP
		_ = streamMgr.GetOrCreateStream(wire.TopoNamespace, peerNodeIP)
	} else if peerNodeIP != "" {
		wire.PeerNodeIP = peerNodeIP
	}
	wire.IsReady = true
	p = wire.carrier
	go wire.K8sStoreGWire()
}

// GetWireByUID returns wire matching the provided namespace and linkUID.
func GetWireByUID(namespace string, linkUID int) (*GRPCWire, bool) {
	return wires.GetWire(namespace, linkUID)
}

// For the given uid if the wire exists, then update the wire properties.
// Returns true if a wire exists, also the wire structure that got modified
func UpdateWireByUID(namespace string, linkUID int, peerIntfId int64, peerNodeIP string, stopC chan struct{}) (*GRPCWire, bool) {
	wires.mu.Lock()
	wire, ok := wires.wires[linkKey{
		namespace: namespace,
		linkUID:   linkUID,
	}]
	wires.mu.Unlock()
	if ok {
		wire.UpdateWire(peerIntfId, peerNodeIP, stopC)
	}
	return wire, ok
}

// WireDownByUID stops packet collection and cleans up the wire for the given link UID.
func WireDownByUID(namespace string, linkUID int) error {
	wires.mu.Lock()
	wire, ok := wires.wires[linkKey{
		namespace: namespace,
		linkUID:   linkUID,
	}]
	if !ok {
		for _, w := range wires.wires {
			if w.UID == linkUID && (namespace == "" || w.TopoNamespace == namespace || w.LocalPodNetNS == namespace) {
				wire = w
				ok = true
				break
			}
		}
	}
	wires.mu.Unlock()

	if ok {
		grpcOvrlyLogger.Infof("WireDownByUID: Removing wire from db, %s@%s-%s@%d, peer fid %d, link uid %d",
			wire.LocalPodName, wire.LocalPodIfaceName, wire.LocalNodeIfaceName, wire.LocalNodeIfaceID, wire.WireIfaceIDOnPeerNode, linkUID)
		return RemoveWireAcrosAll(wire, true)
	}
	grpcOvrlyLogger.Infof("WireDownByUID: Did not find entry to make down from db, uid %d, ns %s",
		linkUID, namespace)
	return nil
}

// AddWireInMemNDataStore populates the active wire map and updates K8s status store.
func AddWireInMemNDataStore(wire *GRPCWire, handle *os.File) int {
	/* Populate the active wire map and returns the number of currently added active wires. */
	wires.AddInMemNDataStore(wire, handle)
	return len(wires.wires)
}

// -------------------------------------------------------------------------------------------------
// DeleteWire cleans up the active wire map and returns the number of currently added active wire.
func DeleteWire(wire *GRPCWire) int {
	wires.AtomicDelete(wire)
	return len(wires.wires)
}

// -----------------------------------------------------------------------------------------------------------
// This function is used for delete operation. It deletes all the wires connected with the pod.
// This function clear up the in-memory data base as well as the K8S Datastore.
func DeletePodWires(namespace string, podName string) error {
	var errs errlist.List
	for {
		aW, _ := ExtractOneWireByPod(namespace, podName)
		if aW == nil {
			break
		}

		// Since this wire is already extracted, so it no more preset in in-memory-map. Next we need to clear only the K8S data store.
		if err := RemoveWireAcrosAll(aW, false); err != nil {
			grpcOvrlyLogger.Infof("[WIRE-DELETE]:Error Removing local-iface@pod : %s@%s for wire UID: %d, iface id %d : %v", aW.LocalPodIfaceName, aW.LocalPodName, aW.UID, aW.LocalNodeIfaceID, err)
			errs.Add(err)
		} else {
			grpcOvrlyLogger.Infof("[WIRE-DELETE]:Removed local-iface@pod : %s@%s for wire UID: %d, iface id %d", aW.LocalPodIfaceName, aW.LocalPodName, aW.UID, aW.LocalNodeIfaceID)
		}
	}
	if errs.Err() != nil {
		return fmt.Errorf("[WIRE-DELETE]:failed to remove all grpc-wires for pod %s@%s: %w", podName, namespace, errs.Err())
	}
	grpcOvrlyLogger.Infof("[WIRE-DELETE]:All grpc-wires for pod %s:%s is deleted", namespace, podName)
	return nil
}

// ----------------------------------------------------------------------------------------------------------
// Cleanup function for clearing up the in-memory wire map anf the K8S data store, when the meshnet cni plugin
// instructs the meshenet daemon to destroy a wire. Before deleting this function stops the thread for receiving
// packets from the pod connected to this wire.
// input parameter imMem set to true to clear the in-memory wire map.
func RemoveWireAcrosAll(wire *GRPCWire, inMem bool) error {

	if wire == nil {
		grpcOvrlyLogger.Infof("[WIRE-DELETE]:Null wire. This wire is already removed")
		return nil
	}

	// stop the packet receive thread for this pod
	stopCarrier(wire)
	wire.mu.Lock()
	wire.CloseStopC()
	wire.IsReady = false
	wire.mu.Unlock()

	// Close and remove the TAP file handle
	_ = wires.CloseAndRemoveHandle(wire.LocalNodeIfaceID)

	// Remove the TAP link from the container netns if present
	podNs, err := ns.GetNS(wire.LocalPodNetNS)
	if err == nil {
		_ = podNs.Do(func(_ ns.NetNS) error {
			if link, err := netlink.LinkByName(wire.LocalPodIfaceName); err == nil {
				return netlink.LinkDel(link)
			}
			return nil
		})
		podNs.Close()
	}

	// clean up in-memory wire-map
	if inMem {
		wires.AtomicDelete(wire) // Deleting the wire from in-memory data
	}
	//delete from data-store
	wire.K8sDelGWire()
	grpcOvrlyLogger.Infof("[WIRE-DELETE]:Successfully removed grpc wire for link %d, iface id %d.", wire.UID, wire.LocalNodeIfaceID)
	return nil
}

// -----------------------------------------------------------------------------------------------------------
// Generate the name of the interface to be placed on the node
func GenNodeIfaceName(podName string, podIfaceName string) (string, error) {
	id := NextIndex()
	ifaceName := fmt.Sprintf("%.5s%.5s-%04d", podName, podIfaceName, id)
	return ifaceName, nil
}

type packetSender interface {
	Send(pkt *mpb.Packet) bool
}

// RecvFrmLocalPodThread reads packets from the local TAP interface and forwards them over the gRPC stream.
func RecvFrmLocalPodThread(wire *GRPCWire, locIfNm string) error {
	tapFile, err := GetHostIntfHndl(wire.LocalNodeIfaceID)
	if err != nil {
		grpcOvrlyLogger.Errorf("[Packet Receive thread] For pod %s failed to retrieve TAP handle for interface %s/%d. error: %v", wire.LocalPodName, wire.LocalNodeIfaceName, wire.LocalNodeIfaceID, err)
		return err
	}

	wire.mu.Lock()
	peerIP := wire.PeerNodeIP
	topoNs := wire.TopoNamespace
	wire.mu.Unlock()

	if peerIP != "" {
		_ = streamMgr.GetOrCreateStream(topoNs, peerIP)
	}
	defer func() {
		wire.mu.Lock()
		currIP := wire.PeerNodeIP
		currNs := wire.TopoNamespace
		wire.mu.Unlock()
		if currIP != "" {
			streamMgr.ReleaseStream(currNs, currIP)
		}
	}()

	return forwardPackets(tapFile, nil, wire, locIfNm)
}

func forwardPackets(reader io.Reader, sender packetSender, wire *GRPCWire, locIfNm string) error {
	type readResult struct {
		buf *[]byte
		n   int
		err error
	}
	readChan := make(chan readResult, 1)
	go func() {
		for {
			bufPtr := packetPool.Get().(*[]byte)
			n, err := reader.Read(*bufPtr)
			select {
			case readChan <- readResult{buf: bufPtr, n: n, err: err}:
			case <-wire.StopC:
				packetPool.Put(bufPtr)
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-wire.StopC:
			grpcOvrlyLogger.Infof("RecvFrmLocalPodThread: closing connection with remote peer-iface@peer-node-ip: %d@%s/%d from %s@%s",
				wire.WireIfaceIDOnPeerNode, wire.PeerNodeIP, wire.LocalNodeIfaceID, wire.LocalPodName, wire.LocalPodIfaceName)
			if closer, ok := reader.(io.Closer); ok {
				_ = closer.Close()
			}
			return io.EOF
		case res := <-readChan:
			bufPtr := res.buf
			if res.err != nil {
				if bufPtr != nil {
					packetPool.Put(bufPtr)
				}
				select {
				case <-wire.StopC:
					return io.EOF
				default:
					grpcOvrlyLogger.Errorf("RecvFrmLocalPodThread: error reading from TAP interface %s: %v", locIfNm, res.err)
					return res.err
				}
			}
			n := res.n
			if n <= 0 {
				if bufPtr != nil {
					packetPool.Put(bufPtr)
				}
				continue
			}

			frame := (*bufPtr)[:n]

			wire.mu.Lock()
			isReady := wire.IsReady
			peerIntfID := wire.WireIfaceIDOnPeerNode
			peerNodeIP := wire.PeerNodeIP
			topoNs := wire.TopoNamespace
			wire.mu.Unlock()

			if !isReady || peerIntfID <= 0 || peerNodeIP == "" {
				// Remote peer handshake is still in progress; skip sending to unassigned wire ID 0
				packetPool.Put(bufPtr)
				continue
			}

			payload := &mpb.Packet{
				RemotIntfId: peerIntfID,
				Frame:       frame,
			}

			// Decoding is for logging only. With jumbo MTUs every packet
			// can exceed largeFrameLen, so only decode at debug verbosity,
			// and at most once per largeFrameLogInterval across all wires.
			if n > largeFrameLen && grpcOvrlyLogger.Logger.IsLevelEnabled(log.DebugLevel) {
				if ok, skipped := largeFrameLogLimiter.allow(time.Now()); ok {
					pktType := DecodeFrame(payload.Frame)
					grpcOvrlyLogger.Debugf("RecvFrmLocalPodThread: unusually large packet received from local pod (may be GRO enabled). size: %d, pkt:%s (%d more large packets since last report)", n, pktType, skipped)
				}
			}

			sent := false
			if sender != nil {
				sent = sender.Send(payload)
			} else {
				sent = streamMgr.Send(topoNs, peerNodeIP, payload)
			}
			if !sent {
				grpcOvrlyLogger.Debugf("RecvFrmLocalPodThread: Could not queue packet over stream %s@%s (queue full)", wire.LocalPodName, wire.LocalNodeIfaceName)
			}
			packetPool.Put(bufPtr)
		}
	}
}
