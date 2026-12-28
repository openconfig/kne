// Package meshnet implements the meshnet daemon controller loop, K8s topology resource watching,
// and gRPC wire/vxLAN link reconciliation.
package meshnet

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/logging"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/grpclog"
	"google.golang.org/grpc/reflection"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"

	topologyclientv1 "github.com/openconfig/kne/third_party/meshnet/api/clientset/v1beta1"
	"github.com/openconfig/kne/third_party/meshnet/utils/wireutil"

	mpb "github.com/openconfig/kne/third_party/meshnet/daemon/proto/meshnet/v1beta1"
)

// Config defines configuration options for initializing the Meshnet daemon server.
type Config struct {
	Port     int
	GRPCOpts []grpc.ServerOption
}

// Meshnet represents the main daemon service instance handling Kubernetes topology reconciliation and gRPC wire protocol RPCs.
type Meshnet struct {
	mpb.UnimplementedLocalServer
	mpb.UnimplementedRemoteServer
	mpb.UnimplementedWireProtocolServer
	config            Config
	kClient           kubernetes.Interface
	tClient           topologyclientv1.Interface
	GWireDynClient    *dynamic.DynamicClient
	rCfg              *rest.Config
	s                 *grpc.Server
	lis               net.Listener
	nodeIP            string
	interNodeLinkType string
	topoCache         *TopologyCache
	reconcileQueue    *ReconcileQueue
}

var mnetdLogger *log.Entry = nil

// InitLogger initializes the logrus logger for the meshnet daemon.
func InitLogger() {
	mnetdLogger = log.WithFields(log.Fields{"daemon": "meshnetd"})
}

func restConfig() (*rest.Config, error) {
	mnetdLogger.Infof("Trying in-cluster configuration")
	rCfg, err := rest.InClusterConfig()
	if err != nil {
		kubecfg := filepath.Join(".kube", "config")
		if home := homedir.HomeDir(); home != "" {
			kubecfg = filepath.Join(home, kubecfg)
		}
		mnetdLogger.Infof("Falling back to kubeconfig: %q", kubecfg)
		rCfg, err = clientcmd.BuildConfigFromFlags("", kubecfg)
		if err != nil {
			mnetdLogger.Infof("error in Falling back to kubeconfig: %v", err)
			return nil, err
		}
	}
	if rCfg.QPS < 100 {
		rCfg.QPS = 100
	}
	if rCfg.Burst < 200 {
		rCfg.Burst = 200
	}
	return rCfg, nil
}

// New creates and initializes a new Meshnet daemon instance with gRPC server options and K8s clientsets.
func New(cfg Config) (*Meshnet, error) {
	rCfg, err := restConfig()
	if err != nil {
		return nil, err
	}
	kClient, err := kubernetes.NewForConfig(rCfg)
	if err != nil {
		return nil, err
	}
	tClient, err := topologyclientv1.NewForConfig(rCfg)
	if err != nil {
		return nil, err
	}
	gwireDynClient, err := dynamic.NewForConfig(rCfg)
	if err != nil {
		return nil, err
	}

	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		return nil, err
	}
	// If the link type is GRPC then set the GRPC logging level to LevelNone
	// Otherwise there will be GRPC log for every packet sent as for link type GRPC, GRPC is also the data-plane. This is too
	// much of log that does not help in debugging and K8S does log rotation very frequently.
	var svr *grpc.Server
	lnkTyp := os.Getenv("INTER_NODE_LINK_TYPE")
	if lnkTyp == wireutil.INTER_NODE_LINK_GRPC {
		// Large HTTP/2 flow-control windows and message limits are only needed
		// when gRPC carries the packet data plane; in VXLAN mode peer-to-peer
		// gRPC only carries small control RPCs (e.g. SetWireCarrier).
		grpcOpts := []grpc.ServerOption{
			grpc.InitialWindowSize(4 * 1024 * 1024),      // 4MB stream window
			grpc.InitialConnWindowSize(16 * 1024 * 1024), // 16MB connection window
			grpc.MaxRecvMsgSize(64 * 1024 * 1024),
			grpc.MaxSendMsgSize(64 * 1024 * 1024),
		}
		svr = grpc.NewServer(append(grpcOpts, cfg.GRPCOpts...)...)
	} else {
		svr = newServerWithLogging(cfg.GRPCOpts...)
	}

	m := &Meshnet{
		config:            cfg,
		rCfg:              rCfg,
		kClient:           kClient,
		tClient:           tClient,
		GWireDynClient:    gwireDynClient,
		lis:               lis,
		s:                 svr,
		nodeIP:            os.Getenv("HOST_IP"),
		interNodeLinkType: lnkTyp,
		topoCache:         NewTopologyCache(),
		reconcileQueue:    NewReconcileQueue(50 * time.Millisecond),
	}
	mpb.RegisterLocalServer(m.s, m)
	mpb.RegisterRemoteServer(m.s, m)
	mpb.RegisterWireProtocolServer(m.s, m)
	reflection.Register(m.s)

	// After server is registered, reduce logging if link type is GRPC
	if lnkTyp == wireutil.INTER_NODE_LINK_GRPC {
		// Stop all Info, Warning, Error
		grpclog.SetLoggerV2(grpclog.NewLoggerV2WithVerbosity(io.Discard, io.Discard, io.Discard, 0))
		// see Error/Fatal, but opt out on Info
		//grpclog.SetLoggerV2(grpclog.NewLoggerV2WithVerbosity(ioutil.Discard, ioutil.Discard, os.Stderr, 0))
		mnetdLogger.Infof("Enabled GRPC logging for Error and Fatal only. Disabled Info & Warning logs.")
	}

	return m, nil
}

// Serve starts the gRPC server listening on the configured port.
func (m *Meshnet) Serve() error {
	mnetdLogger.Infof("GRPC server has started on port: %d", m.config.Port)
	return m.s.Serve(m.lis)
}

// Stop gracefully stops the gRPC server instance.
func (m *Meshnet) Stop() {
	m.s.Stop()
}

func interceptorLogger(l log.FieldLogger) logging.Logger {
	return logging.LoggerFunc(func(_ context.Context, lvl logging.Level, msg string, fields ...any) {
		f := make(map[string]any, len(fields)/2)
		i := logging.Fields(fields).Iterator()
		for i.Next() {
			k, v := i.At()
			f[k] = v
		}
		entry := l.WithFields(f)

		if f["grpc.method"] == "SetWireCarrier" && lvl == logging.LevelInfo {
			entry.Debug(msg)
			return
		}

		switch lvl {
		case logging.LevelDebug:
			entry.Debug(msg)
		case logging.LevelInfo:
			entry.Info(msg)
		case logging.LevelWarn:
			entry.Warn(msg)
		case logging.LevelError:
			entry.Error(msg)
		default:
			entry.Info(msg)
		}
	})
}

func replaceGrpcLogger(logger *log.Entry) {
	grpclog.SetLoggerV2(grpclog.NewLoggerV2(
		logger.WriterLevel(log.InfoLevel),
		logger.WriterLevel(log.WarnLevel),
		logger.WriterLevel(log.ErrorLevel),
	))
}

func newServerWithLogging(opts ...grpc.ServerOption) *grpc.Server {
	lEntry := log.NewEntry(log.StandardLogger())
	replaceGrpcLogger(lEntry)
	opts = append(opts,
		grpc.ChainUnaryInterceptor(
			logging.UnaryServerInterceptor(interceptorLogger(lEntry)),
		),
		grpc.ChainStreamInterceptor(
			logging.StreamServerInterceptor(interceptorLogger(lEntry)),
		),
	)
	return grpc.NewServer(opts...)
}
