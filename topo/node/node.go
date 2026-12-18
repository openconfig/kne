package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openconfig/gnmi/errlist"
	tpb "github.com/openconfig/kne/proto/topo"
	topologyv1 "github.com/openconfig/kne/third_party/meshnet/api/types/v1beta1"
	scraplinetwork "github.com/scrapli/scrapligo/driver/network"
	scrapliopts "github.com/scrapli/scrapligo/driver/options"
	scraplilogging "github.com/scrapli/scrapligo/logging"
	scrapliplatform "github.com/scrapli/scrapligo/platform"
	scrapliutil "github.com/scrapli/scrapligo/util"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	log "k8s.io/klog/v2"
	"k8s.io/utils/pointer"
)

type Interface interface {
	Name() string
	GetNamespace() string
	GetProto() *tpb.Node
	String() string
}

type Implementation interface {
	// TopologySpecs provides a custom implementation for providing
	// one or more meshnet resource spec for a node type
	TopologySpecs(context.Context) ([]*topologyv1.Topology, error)
	// Create provides a custom implementation of pod creation
	// for a node type. Requires context, Kubernetes client interface and namespace.
	Create(context.Context) error
	// Status provides a custom implementation of accessing vendor node status.
	// Requires context, Kubernetes client interface and namespace.
	Status(context.Context) (Status, error)
	// Delete provides a custom implementation of pod creation
	// for a node type. Requires context, Kubernetes client interface and namespace.
	Delete(context.Context) error
	// Pods provides a custom implementation for querying all pods created for
	// for a node. Requires context, Kubernetes client interface and namespace.
	Pods(context.Context) ([]*corev1.Pod, error)
	// Services provides a custom implementation for querying all services created
	// for a node. Implementations embedding *Impl that override Services must
	// also override MatchServices (for example, returning nil, false) so batched
	// service checks fall back to Services.
	Services(context.Context) ([]*corev1.Service, error)
	// BackToBackLoop returns a bool if the node supports links directly between
	// two ports on the same node.
	BackToBackLoop() bool
	// ValidateConstraints validates the host with the node's constraints.
	ValidateConstraints() error
	// DefaultNodeConstraints exports the node's default constraints.
	DefaultNodeConstraints() Constraints
}

// Certer provides an interface for working with certs on nodes.
type Certer interface {
	GenerateSelfSigned(context.Context) error
}

// ConfigPusher provides an interface for performing config pushes to the node.
type ConfigPusher interface {
	ConfigPush(context.Context, io.Reader) error
}

// Resetter provides Reset interface to nodes.
type Resetter interface {
	ResetCfg(ctx context.Context) error
}

// ServiceIndex indexes Kubernetes Services in a namespace by pod label and
// service name so callers can match many nodes from a single namespace-wide
// List response. Callers must not mutate the maps or slices in ServiceIndex.
type ServiceIndex struct {
	ByPod  map[string][]*corev1.Service
	ByName map[string]*corev1.Service
}

// NewServiceIndex builds a ServiceIndex from a namespace-wide ServiceList.
// Services grouped under each pod label are sorted by Name to match
// (*Impl).Services.
func NewServiceIndex(list *corev1.ServiceList) *ServiceIndex {
	idx := &ServiceIndex{
		ByPod:  map[string][]*corev1.Service{},
		ByName: map[string]*corev1.Service{},
	}
	if list == nil {
		return idx
	}
	for i := range list.Items {
		s := &list.Items[i]
		idx.ByName[s.Name] = s
		if pod := s.Labels["pod"]; pod != "" {
			idx.ByPod[pod] = append(idx.ByPod[pod], s)
		}
	}
	for _, svcs := range idx.ByPod {
		sort.Slice(svcs, func(i, j int) bool {
			return svcs[i].Name < svcs[j].Name
		})
	}
	return idx
}

// ServiceMatcher is an optional interface implemented by nodes that can match
// their Kubernetes Services from a pre-fetched namespace-wide ServiceIndex.
// Implementations that require custom lookup logic (for example, via a vendor
// CRD) return (nil, false) so callers fall back to Services.
type ServiceMatcher interface {
	MatchServices(idx *ServiceIndex) (svcs []*corev1.Service, ok bool)
}

// Node is the base interface for all node implementations in KNE.
type Node interface {
	Interface
	Implementation
}

type Status string

const (
	StatusPending Status = "PENDING"
	StatusRunning Status = "RUNNING"
	StatusFailed  Status = "FAILED"
	StatusUnknown Status = "UNKNOWN"

	ConfigVolumeName    = "startup-config-volume"
	ConfigSrcVolumeName = "startup-config-src-volume"

	OndatraRoleLabel = "ondatra-role"
	OndatraRoleDUT   = "DUT"
	OndatraRoleATE   = "ATE"
)

type NewNodeFn func(n *Impl) (Node, error)

var (
	mu          sync.Mutex
	vendorTypes = map[tpb.Vendor]NewNodeFn{}
	tempCfgDir  = DefaultConfigDir
)

// Constraints struct holds the values for node constraints like CPU, Memory.
// The constraints are represented as strings grok format.
// For example, CPU: "1000m" or "500m" , etc. Memory: "1Gi" or "2Gi" etc.
type Constraints struct {
	CPU    string
	Memory string
}

var (
	// Stubs for testing
	kernelConstraintValue = kernelConstraintValueImpl
)

func kernelConstraintValueImpl(constraint string) (int, error) {
	constraintData, err := os.ReadFile(convertSysctlNameToProcSysPath(constraint))
	if err != nil {
		return 0, err
	}
	kcValue, err := strconv.Atoi(strings.TrimSpace(string(constraintData)))
	if err != nil {
		return 0, fmt.Errorf("failed to convert kernel constraint data: %s error: %w", string(constraintData), err)
	}
	return kcValue, nil
}

// Vendor registers the vendor type with the topology manager.
func Vendor(v tpb.Vendor, fn NewNodeFn) {
	mu.Lock()
	if _, ok := vendorTypes[v]; ok {
		panic(fmt.Sprintf("duplicate registration for %T", v))
	}
	vendorTypes[v] = fn
	mu.Unlock()
}

// Impl is a topology node in the cluster.
type Impl struct {
	Namespace  string
	KubeClient kubernetes.Interface
	RestConfig *rest.Config
	Proto      *tpb.Node
	BasePath   string
	Kubecfg    string
}

// New creates a new node for use in the k8s cluster.  Configure will push the node to
// the cluster.
func New(namespace string, pb *tpb.Node, kClient kubernetes.Interface, rCfg *rest.Config, bp, kubecfg string) (Node, error) {
	return getImpl(&Impl{
		Namespace:  namespace,
		Proto:      pb,
		KubeClient: kClient,
		RestConfig: rCfg,
		BasePath:   bp,
		Kubecfg:    kubecfg,
	})
}

func (n *Impl) GetProto() *tpb.Node {
	return n.Proto
}

func (n *Impl) GetNamespace() string {
	return n.Namespace
}

func (n *Impl) String() string {
	return fmt.Sprintf("%q (vendor: %q, model: %q)", n.Proto.Name, n.Proto.Vendor, n.Proto.Model)
}

func (n *Impl) TopologySpecs(context.Context) ([]*topologyv1.Topology, error) {
	links, err := GetNodeLinks(n.Proto)
	if err != nil {
		return nil, err
	}

	// by default each node will result in exactly one topology resource
	// with multiple links
	return []*topologyv1.Topology{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: n.Proto.Name,
			},
			Spec: topologyv1.TopologySpec{
				Links: links,
			},
		},
	}, nil
}

const (
	DefaultInitContainerImage = "us-west1-docker.pkg.dev/kne-external/kne/init-wait:ga"
)

func ToEnvVar(kv map[string]string) []corev1.EnvVar {
	var envVar []corev1.EnvVar
	for k, v := range kv {
		envVar = append(envVar, corev1.EnvVar{
			Name:  k,
			Value: v,
		})
	}
	return envVar
}

func ToResourceRequirements(kv map[string]string) corev1.ResourceRequirements {
	r := corev1.ResourceRequirements{
		Requests: map[corev1.ResourceName]resource.Quantity{},
	}
	if v, ok := kv["cpu"]; ok {
		r.Requests["cpu"] = resource.MustParse(v)
	}
	if v, ok := kv["memory"]; ok {
		r.Requests["memory"] = resource.MustParse(v)
	}
	return r
}

// ServiceReadinessProbe returns a TCPSocket readiness probe for the node if a probeable service
// (e.g. ssh, gnmi) is defined in its service map.
func ServiceReadinessProbe(pb *tpb.Node) *corev1.Probe {
	if pb == nil || len(pb.Services) == 0 {
		return nil
	}
	keys := make([]uint32, 0, len(pb.Services))
	for k := range pb.Services {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	// Prefer SSH first (typically available at boot across all NOS), then gNMI
	preferred := []string{"ssh", "gnmi"}
	for _, pref := range preferred {
		for _, k := range keys {
			svc := pb.Services[k]
			if svc == nil {
				continue
			}
			matched := strings.EqualFold(svc.Name, pref)
			if !matched {
				for _, name := range svc.Names {
					if strings.EqualFold(name, pref) {
						matched = true
						break
					}
				}
			}
			if matched {
				port := int(svc.Inside)
				if port == 0 {
					port = int(k)
				}
				if port > 0 {
					return &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							TCPSocket: &corev1.TCPSocketAction{
								Port: intstr.FromInt(port),
							},
						},
						InitialDelaySeconds: 10,
						PeriodSeconds:       10,
						FailureThreshold:    60,
					}
				}
			}
		}
	}
	return nil
}

// Create will create the node in the k8s cluster with all services and config
// maps.
func (n *Impl) Create(ctx context.Context) error {
	if err := n.CreatePod(ctx); err != nil {
		return fmt.Errorf("node %s failed to create pod %w", n.Name(), err)
	}
	if err := n.CreateService(ctx); err != nil {
		return fmt.Errorf("node %s failed to create service %w", n.Name(), err)
	}
	return nil
}

// ValidateConstraints will check the host constraints and returns a list of errors for cases which do not meet
// the constraints
func (n *Impl) ValidateConstraints() error {
	hostConstraints := n.GetProto().GetHostConstraints()
	if hostConstraints == nil {
		return nil
	}
	var errorList errlist.List
	for _, hc := range hostConstraints {
		switch v := hc.GetConstraint().(type) {
		case *tpb.HostConstraint_KernelConstraint:
			log.Infof("Validating %s constraint for node %s", v.KernelConstraint.GetName(), n.String())
			kcValue, err := kernelConstraintValue(v.KernelConstraint.Name)
			if err != nil {
				errorList.Add(err)
				continue
			}
			switch k := v.KernelConstraint.GetConstraintType().(type) {
			case *tpb.KernelParam_BoundedInteger:
				if err := validateBoundedInteger(k.BoundedInteger, kcValue); err != nil {
					errorList.Add(fmt.Errorf("failed to validate kernel constraint error: %w", err))
				}
			}
		default:
			return nil
		}
	}

	return errorList.Err()
}

// DefaultNodeConstraints - Returns default constraints of the node. It returns an empty struct by default.
func (n *Impl) DefaultNodeConstraints() Constraints {
	return Constraints{}
}

// validateBoundedInteger - Evaluates a constraint if is within a bound of max - min integer. It defaults any unspecified upper bound to infinity,
// the lower bound should already default to zero if not specified, validates that lower <= upper in the constraint otherwise error
func validateBoundedInteger(nodeConstraint *tpb.BoundedInteger, hostCons int) error {
	if nodeConstraint.MaxValue == 0 {
		nodeConstraint.MaxValue = math.MaxInt64
	}
	if nodeConstraint.MinValue > nodeConstraint.MaxValue {
		return fmt.Errorf("invalid bounds. Max value %d is less than min value %d", nodeConstraint.MaxValue, nodeConstraint.MinValue)
	}
	if !(nodeConstraint.MinValue <= int64(hostCons) && int64(hostCons) <= nodeConstraint.MaxValue) {
		return fmt.Errorf("invalid bounded integer constraint. min: %d max %d constraint data %d",
			nodeConstraint.MinValue, nodeConstraint.MaxValue, hostCons)
	}
	return nil
}

// convertSysctlNameToProcSysPath - Constraints need to be read from a specific path in the system which is
// prepended with "proc/sys". The full path needs to be calculated
func convertSysctlNameToProcSysPath(sysctlName string) string {
	sysctlNameParts := strings.Split(sysctlName, ".")
	procSysPath := "/proc/sys/"
	for i, part := range sysctlNameParts {
		procSysPath += part
		if i < len(sysctlNameParts)-1 {
			procSysPath += "/"
		}
	}
	return procSysPath
}

func (n *Impl) readConfig() ([]byte, error) {
	if n.Proto == nil || n.Proto.Config == nil {
		return nil, nil
	}
	switch v := n.Proto.Config.GetConfigData().(type) {
	case *tpb.Config_File:
		if v == nil {
			return nil, nil
		}
		return os.ReadFile(filepath.Join(n.BasePath, v.File))
	case *tpb.Config_Data:
		if v == nil {
			return nil, nil
		}
		return v.Data, nil
	case nil:
		return nil, nil
	default:
		return nil, fmt.Errorf("config type not supported: %T", v)
	}
}

// CreateConfig creates a boot config for the node based on the underlying proto.
// A volume containing the boot config is returned. If the config size is <3MB
// then a ConfigMap is created as the volume source. Else a temporary file
// is written with the boot config to serve as a HostPath volume source.
func (n *Impl) CreateConfig(ctx context.Context) (*corev1.Volume, error) {
	data, err := n.readConfig()
	if err != nil {
		return nil, err
	}

	var vs corev1.VolumeSource
	switch size := len(data); {
	case size == 0: // no config data in proto, return a nil volume
		return nil, nil
	case size < 1048576: // size less than 1MB, use configMap
		name := fmt.Sprintf("%s-config", n.Proto.Name)
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Data: map[string]string{
				n.Proto.Config.ConfigFile: string(data),
			},
		}
		sCM, err := n.KubeClient.CoreV1().ConfigMaps(n.Namespace).Create(ctx, cm, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		log.V(1).Infof("Created config ConfigMap:\n%v\n", sCM)
		vs = corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: name,
				},
			},
		}
	default: // size greater than 1MB, use hostPath
		path, err := writeConfigFile(tempCfgDir, n.Proto.Name, data)
		if err != nil {
			return nil, fmt.Errorf("failed to write startup config file: %w", err)
		}
		log.V(1).Infof("Created config file %s", path)
		vs = corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{
				Path: path,
			},
		}
	}
	return &corev1.Volume{
		Name:         ConfigVolumeName,
		VolumeSource: vs,
	}, nil
}

// CreatePod creates a Pod for the Node based on the underlying proto.
func (n *Impl) CreatePod(ctx context.Context) error {
	pb := n.Proto
	links, err := GetNodeLinks(pb)
	if err != nil {
		return err
	}
	log.Infof("Creating Pod:\n %+v", pb)
	initContainerImage := pb.Config.InitImage
	if initContainerImage == "" {
		initContainerImage = DefaultInitContainerImage
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: pb.Name,
			Labels: map[string]string{
				"app":  pb.Name,
				"topo": n.Namespace,
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name:  fmt.Sprintf("init-%s", pb.Name),
				Image: initContainerImage,
				Args: []string{
					fmt.Sprintf("%d", len(links)+1),
					fmt.Sprintf("%d", pb.Config.Sleep),
				},
				ImagePullPolicy: "IfNotPresent",
			}},
			Containers: []corev1.Container{{
				Name:            pb.Name,
				Image:           pb.Config.Image,
				Command:         pb.Config.Command,
				Args:            pb.Config.Args,
				Env:             ToEnvVar(pb.Config.Env),
				Resources:       ToResourceRequirements(pb.Constraints),
				ImagePullPolicy: "IfNotPresent",
				SecurityContext: &corev1.SecurityContext{
					Privileged: pointer.Bool(true),
				},
				ReadinessProbe: ServiceReadinessProbe(pb),
			}},
			TerminationGracePeriodSeconds: pointer.Int64(0),
			EnableServiceLinks:            pointer.Bool(false),
			NodeSelector:                  map[string]string{},
			Affinity: &corev1.Affinity{
				PodAntiAffinity: &corev1.PodAntiAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
						Weight: 100,
						PodAffinityTerm: corev1.PodAffinityTerm{
							LabelSelector: &metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{{
									Key:      "topo",
									Operator: "In",
									Values:   []string{n.Namespace},
								}},
							},
							TopologyKey: "kubernetes.io/hostname",
						},
					}},
				},
			},
		},
	}
	for label, v := range n.GetProto().GetLabels() {
		pod.ObjectMeta.Labels[label] = v
	}
	if pb.Config.ConfigData != nil {
		vol, err := n.CreateConfig(ctx)
		if err != nil {
			return err
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, *vol)
		vm := corev1.VolumeMount{
			Name:      ConfigVolumeName,
			MountPath: pb.Config.ConfigPath + "/" + pb.Config.ConfigFile,
			ReadOnly:  true,
		}
		if vol.VolumeSource.ConfigMap != nil {
			vm.SubPath = pb.Config.ConfigFile
		}
		for i, c := range pod.Spec.Containers {
			pod.Spec.Containers[i].VolumeMounts = append(c.VolumeMounts, vm)
		}
	}
	sPod, err := n.KubeClient.CoreV1().Pods(n.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	log.V(1).Infof("Pod created:\n%+v\n", sPod)
	return nil
}

func k8sServiceType(t tpb.Service_Type) corev1.ServiceType {
	switch t {
	case tpb.Service_NODE_PORT:
		return corev1.ServiceTypeNodePort
	case tpb.Service_CLUSTER_IP:
		return corev1.ServiceTypeClusterIP
	case tpb.Service_LOAD_BALANCER, tpb.Service_UNKNOWN:
		fallthrough
	default:
		return corev1.ServiceTypeLoadBalancer
	}
}

func serviceNameForType(nodeName string, svcType corev1.ServiceType) string {
	switch svcType {
	case corev1.ServiceTypeNodePort:
		return fmt.Sprintf("service-%s-nodeport", nodeName)
	case corev1.ServiceTypeClusterIP:
		return fmt.Sprintf("service-%s-clusterip", nodeName)
	default:
		return fmt.Sprintf("service-%s", nodeName)
	}
}

var (
	// DefaultV6ProxyImage is the default container image used for the IPv6 NodePort socat proxy.
	// It is a mirror of docker.io/alpine/socat in the public KNE Artifact Registry, so clusters
	// without Docker Hub egress can still pull it (and internal VM images pre-pull it).
	DefaultV6ProxyImage = "us-west1-docker.pkg.dev/kne-external/kne/alpine/socat:1.8.1.3"
)

const (
	defaultSocatMaxChildren = 64
	// v6ProxyRunAsUser is the UID/GID the socat proxy container runs as. An explicit
	// non-root UID is required, not just RunAsNonRoot: the upstream socat image declares
	// no USER, so its configured UID is 0 and the kubelet would reject the container with
	// "container has runAsNonRoot and image will run as root". socat only needs to bind a
	// NodePort (always >1024) and dial loopback, so it requires no privileges.
	v6ProxyRunAsUser = 65532
)

// v6ProxyShellCommand returns the /bin/sh -c command that runs socat to forward
// external IPv6 traffic on nodePort to 127.0.0.1:nodePort. When BBR is allowed
// by the host kernel, it requests TCP_CONGESTION=bbr (level 6 = IPPROTO_TCP,
// optname 13 = TCP_CONGESTION) on the WAN-facing listening socket so streams
// leaving the cluster ramp up reliably without setting BBR host-wide.
func v6ProxyShellCommand(nodePort int32) string {
	return fmt.Sprintf(
		`opts="fork,reuseaddr,max-children=%d"; grep -qw bbr /proc/sys/net/ipv4/tcp_allowed_congestion_control 2>/dev/null && opts="$opts,setsockopt-string=6:13:bbr"; exec socat "TCP6-LISTEN:%d,$opts" "TCP4:127.0.0.1:%d"`,
		defaultSocatMaxChildren, nodePort, nodePort,
	)
}

// CreateService creates services for the node based on the underlying proto.
func (n *Impl) CreateService(ctx context.Context) (rErr error) {
	if len(n.Proto.Services) == 0 {
		log.Info("no services found")
		return nil
	}

	keys := make([]uint32, 0, len(n.Proto.Services))
	for k := range n.Proto.Services {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	groups := map[corev1.ServiceType][]corev1.ServicePort{}
	for _, k := range keys {
		v := n.Proto.Services[k]
		if v.Outside != 0 {
			log.Warningf("Outside should not be set by user. The key is used as the target external port")
		}
		nodePort := v.NodePort
		if nodePort > math.MaxUint16 {
			return fmt.Errorf("node port %d out of range (max: %d)", k, math.MaxUint16)
		}
		if k > math.MaxUint16 {
			return fmt.Errorf("service port %d out of range (max: %d)", k, math.MaxUint16)
		}
		sp := corev1.ServicePort{
			Protocol:   "TCP",
			Port:       int32(k),
			NodePort:   int32(nodePort),
			TargetPort: intstr.FromInt(int(v.Inside)),
			Name:       v.Name,
		}
		st := k8sServiceType(v.Type)
		groups[st] = append(groups[st], sp)
	}

	var createdServices []*corev1.Service
	defer func() {
		if rErr != nil {
			for _, sS := range createdServices {
				_ = n.KubeClient.CoreV1().Services(n.Namespace).Delete(ctx, sS.Name, metav1.DeleteOptions{})
			}
		}
	}()

	typeOrder := []corev1.ServiceType{
		corev1.ServiceTypeLoadBalancer,
		corev1.ServiceTypeNodePort,
		corev1.ServiceTypeClusterIP,
	}

	for _, st := range typeOrder {
		ports, ok := groups[st]
		if !ok || len(ports) == 0 {
			continue
		}
		svcName := serviceNameForType(n.Name(), st)
		s := &corev1.Service{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Service",
				APIVersion: "v1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: svcName,
				Labels: map[string]string{
					"pod": n.Name(),
				},
			},
			Spec: corev1.ServiceSpec{
				Ports: ports,
				Selector: map[string]string{
					"app": n.Name(),
				},
				Type: st,
			},
		}
		if st == corev1.ServiceTypeLoadBalancer {
			// Do not allocate a NodePort for this LoadBalancer. MetalLB
			// or the equivalent load balancer should handle exposing this service.
			// Large topologies may try to allocate more NodePorts than are
			// supported in default clusters.
			// https://kubernetes.io/docs/concepts/services-networking/service/#load-balancer-nodeport-allocation
			s.Spec.AllocateLoadBalancerNodePorts = pointer.Bool(false)
		}
		sS, err := n.KubeClient.CoreV1().Services(n.Namespace).Create(ctx, s, metav1.CreateOptions{})
		if err != nil {
			return err
		}
		log.Infof("Created Service:\n%v\n", sS)
		createdServices = append(createdServices, sS)
	}

	var proxyContainers []corev1.Container
	for _, sS := range createdServices {
		for _, sp := range sS.Spec.Ports {
			if svc, ok := n.Proto.Services[uint32(sp.Port)]; ok && svc.GetExternalIpv6() {
				if sp.NodePort > 0 {
					proxyContainers = append(proxyContainers, corev1.Container{
						Name:            fmt.Sprintf("socat-%d", sp.NodePort),
						Image:           DefaultV6ProxyImage,
						Command:         []string{"/bin/sh", "-c"},
						Args:            []string{v6ProxyShellCommand(sp.NodePort)},
						ImagePullPolicy: corev1.PullIfNotPresent,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: pointer.Bool(false),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
							RunAsNonRoot: pointer.Bool(true),
							RunAsUser:    pointer.Int64(v6ProxyRunAsUser),
							RunAsGroup:   pointer.Int64(v6ProxyRunAsUser),
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("50m"),
								corev1.ResourceMemory: resource.MustParse("32Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							},
						},
					})
				} else {
					log.Warningf("node %s: service port %d requests external_ipv6 but no NodePort is allocated (service type is %s)", n.Name(), sp.Port, sS.Spec.Type)
				}
			}
		}
	}
	if len(proxyContainers) > 0 {
		dsLabels := map[string]string{
			"app":  fmt.Sprintf("v6proxy-%s", n.Name()),
			"pod":  n.Name(),
			"topo": n.Namespace,
		}
		var ownerRefs []metav1.OwnerReference
		if len(createdServices) > 0 {
			ownerSvc := createdServices[0]
			for _, sS := range createdServices {
				if sS.Spec.Type == corev1.ServiceTypeNodePort {
					ownerSvc = sS
					break
				}
			}
			ownerRefs = []metav1.OwnerReference{
				{
					APIVersion:         "v1",
					Kind:               "Service",
					Name:               ownerSvc.Name,
					UID:                ownerSvc.UID,
					BlockOwnerDeletion: pointer.Bool(true),
					Controller:         pointer.Bool(true),
				},
			}
		}
		proxyDS := &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:            fmt.Sprintf("v6proxy-%s", n.Name()),
				Labels:          dsLabels,
				OwnerReferences: ownerRefs,
			},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{
					MatchLabels: dsLabels,
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: dsLabels,
					},
					Spec: corev1.PodSpec{
						HostNetwork: true,
						DNSPolicy:   corev1.DNSClusterFirstWithHostNet,
						Tolerations: []corev1.Toleration{
							{
								Operator: corev1.TolerationOpExists,
							},
						},
						Containers: proxyContainers,
						// TerminationGracePeriodSeconds is 0 to immediately terminate proxy processes when the topology is torn down.
						TerminationGracePeriodSeconds: pointer.Int64(0),
					},
				},
			},
		}
		sProxyDS, err := n.KubeClient.AppsV1().DaemonSets(n.Namespace).Create(ctx, proxyDS, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create host v6proxy daemonset: %w", err)
		}
		log.Infof("Created host v6proxy daemonset:\n%+v\n", sProxyDS)
	}
	return nil
}

// Delete remove the node from the cluster.
func (n *Impl) Delete(ctx context.Context) error {
	var errs []error
	if err := n.DeleteService(ctx); err != nil {
		errs = append(errs, fmt.Errorf("error deleting service %q: %w", n.Name(), err))
	}
	// Delete Resource for node
	if err := n.DeleteResource(ctx); err != nil {
		errs = append(errs, fmt.Errorf("error deleting resource %q: %w", n.Name(), err))
	}
	return errors.Join(errs...)
}

// DeleteConfig removes the node configmap from the cluster if it exists. If
// a config file hostPath was used for the boot config volume, clean the file up instead.
func (n *Impl) DeleteConfig(ctx context.Context) error {
	pod, err := n.KubeClient.CoreV1().Pods(n.Namespace).Get(ctx, n.Name(), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	for _, vol := range pod.Spec.Volumes {
		if vol.Name != ConfigVolumeName && vol.Name != ConfigSrcVolumeName {
			continue
		}
		switch vs := vol.VolumeSource; {
		case vs.HostPath != nil:
			path := vs.HostPath.Path
			if err := removeConfigFile(tempCfgDir, path); err != nil {
				return err
			}
			log.V(1).Infof("Deleted config file %s", path)
		case vs.ConfigMap != nil:
			name := vs.ConfigMap.LocalObjectReference.Name
			if err := n.KubeClient.CoreV1().ConfigMaps(n.Namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			log.V(1).Infof("Deleted config map %s", name)
		}
	}
	return nil
}

// DeleteService removes the service definition for the Node.
func (n *Impl) DeleteService(ctx context.Context) error {
	var errs []error
	dsName := fmt.Sprintf("v6proxy-%s", n.Name())
	if err := n.KubeClient.AppsV1().DaemonSets(n.Namespace).Delete(ctx, dsName, metav1.DeleteOptions{
		GracePeriodSeconds: pointer.Int64(0),
	}); err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("failed to delete v6proxy daemonset %q: %w", dsName, err))
	}

	svcList, err := n.KubeClient.CoreV1().Services(n.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("pod=%s", n.Name()),
	})
	if err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("failed to list services for node %q: %w", n.Name(), err))
	} else if svcList != nil && len(svcList.Items) > 0 {
		for _, s := range svcList.Items {
			if err := n.KubeClient.CoreV1().Services(n.Namespace).Delete(ctx, s.Name, metav1.DeleteOptions{
				GracePeriodSeconds: pointer.Int64(0),
			}); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, err)
			}
		}
	} else {
		for _, svcName := range []string{
			fmt.Sprintf("service-%s", n.Name()),
			fmt.Sprintf("service-%s-nodeport", n.Name()),
			fmt.Sprintf("service-%s-clusterip", n.Name()),
		} {
			if err := n.KubeClient.CoreV1().Services(n.Namespace).Delete(ctx, svcName, metav1.DeleteOptions{
				GracePeriodSeconds: pointer.Int64(0),
			}); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// DeleteResource removes the resource definition for the Node.
func (n *Impl) DeleteResource(ctx context.Context) error {
	log.Infof("Deleting Resource for Pod:%s", n.Name())
	if err := n.DeleteConfig(ctx); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err := n.KubeClient.CoreV1().Pods(n.Namespace).Delete(ctx, n.Name(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// Exec will make a connection via spdy transport to the Pod and execute the provided command.
// It will wire up stdin, stdout, stderr to provided io channels.
func (n *Impl) Exec(ctx context.Context, cmd []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	req := n.KubeClient.CoreV1().RESTClient().Post().Resource("pods").Name(n.Name()).Namespace(n.Namespace).SubResource("exec")
	opts := &corev1.PodExecOptions{
		Command:   cmd,
		Container: n.Name(),
		Stdin:     true,
		Stdout:    true,
		Stderr:    true,
		TTY:       true,
	}
	if stdin == nil {
		opts.Stdin = false
	}
	req.VersionedParams(
		opts,
		scheme.ParameterCodec,
	)

	exec, err := remotecommand.NewSPDYExecutor(n.RestConfig, "POST", req.URL())
	if err != nil {
		return err
	}
	log.Infof("Execing %s on %s", cmd, n.Name())
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
}

// Status returns the current node state.
func (n *Impl) Status(ctx context.Context) (Status, error) {
	p, err := n.Pods(ctx)
	if err != nil {
		return StatusUnknown, err
	}
	if len(p) != 1 {
		return StatusUnknown, fmt.Errorf("expected exactly one pod for node %s", n.Name())
	}
	switch p[0].Status.Phase {
	case corev1.PodFailed:
		return StatusFailed, nil
	case corev1.PodRunning:
		for _, cond := range p[0].Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				return StatusRunning, nil
			}
		}
	}
	return StatusPending, nil
}

// Name returns the name of the node.
func (n *Impl) Name() string {
	return n.Proto.Name
}

// Pod returns the pod definition for the node.
func (n *Impl) Pods(ctx context.Context) ([]*corev1.Pod, error) {
	p, err := n.KubeClient.CoreV1().Pods(n.Namespace).Get(ctx, n.Name(), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	return []*corev1.Pod{p}, nil
}

// Services returns the service definitions for the node. Types embedding *Impl
// that override Services must also override MatchServices so batched lookups do
// not bypass the custom Services implementation.
func (n *Impl) Services(ctx context.Context) ([]*corev1.Service, error) {
	if len(n.Proto.Services) == 0 {
		return nil, nil
	}
	svcList, err := n.KubeClient.CoreV1().Services(n.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("pod=%s", n.Name()),
	})
	if err != nil {
		return nil, err
	}
	if len(svcList.Items) == 0 {
		s, err := n.KubeClient.CoreV1().Services(n.Namespace).Get(ctx, fmt.Sprintf("service-%s", n.Name()), metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		return []*corev1.Service{s}, nil
	}
	var svcs []*corev1.Service
	for i := range svcList.Items {
		svcs = append(svcs, &svcList.Items[i])
	}
	sort.Slice(svcs, func(i, j int) bool {
		return svcs[i].Name < svcs[j].Name
	})
	return svcs, nil
}

// MatchServices resolves the node's Services from a pre-fetched ServiceIndex,
// preserving (*Impl).Services semantics:
//
//   - Returns (nil, true) when the node declares no services.
//   - Returns (nil, false) when idx is nil so callers fall back to Services.
//   - Returns services labeled pod=<name> sorted by Name when present.
//   - Falls back to service-<name> when the pod label is absent (for example,
//     operator-created services).
//   - Returns (nil, true) when neither exists yet.
func (n *Impl) MatchServices(idx *ServiceIndex) ([]*corev1.Service, bool) {
	if len(n.Proto.GetServices()) == 0 {
		return nil, true
	}
	if idx == nil {
		return nil, false
	}
	if svcs := idx.ByPod[n.Name()]; len(svcs) > 0 {
		return svcs, true
	}
	if svc, ok := idx.ByName[fmt.Sprintf("service-%s", n.Name())]; ok {
		return []*corev1.Service{svc}, true
	}
	return nil, true
}

func getImpl(impl *Impl) (Node, error) {
	mu.Lock()
	defer mu.Unlock()
	if impl == nil {
		return nil, fmt.Errorf("node implementation cannot be nil")
	}
	if impl.Proto == nil {
		return nil, fmt.Errorf("node implementation proto cannot be nil")
	}
	//nolint:staticcheck
	if impl.Proto.Type != tpb.Node_UNKNOWN {
		log.Warningf("node.Type (%v) is a DEPRECATED field, node.Vendor is required", impl.Proto.Type)
	}
	if fn, ok := vendorTypes[impl.Proto.Vendor]; ok {
		return fn(impl)
	}
	return nil, fmt.Errorf("node implementation not found for vendor %v", impl.Proto.Vendor)
}

// PatchCLIConnOpen sets up scrapligo options to work with a tty
// provided by the combination of the bin binary, namespace and the name of the node plus cliCMd command.
// In the context of kne this command is typically `kubectl exec cliCmd`.
func (n *Impl) PatchCLIConnOpen(bin string, cliCmd []string, opts []scrapliutil.Option) []scrapliutil.Option {
	opts = append(opts, scrapliopts.WithSystemTransportOpenBin(bin))

	var args []string
	if n.Kubecfg != "" {
		args = append(args, fmt.Sprintf("--kubeconfig=%s", n.Kubecfg))
	}
	args = append(args, "exec", "-it", "-n", n.GetNamespace(), n.Name(), "--")
	args = append(args, cliCmd...)

	opts = append(opts, scrapliopts.WithSystemTransportOpenArgsOverride(args))

	return opts
}

// GetCLIConn attempts to open the transport channel towards a Network OS and perform scrapligo OnOpen actions
// for a given platform. Retries indefinitely till success and returns a scrapligo network driver instance.
func (n *Impl) GetCLIConn(platform string, opts []scrapliutil.Option) (*scraplinetwork.Driver, error) {
	if log.V(1).Enabled() {
		li, _ := scraplilogging.NewInstance(scraplilogging.WithLevel("debug"),
			scraplilogging.WithLogger(log.Info))
		opts = append(opts, scrapliopts.WithLogger(li))
	}

	for {
		p, err := scrapliplatform.NewPlatform(
			platform,
			n.Name(),
			opts...,
		)
		if err != nil {
			log.Errorf("failed to fetch platform instance for device %s; error: %+v\n", err, n.Name())
			return nil, err
		}

		d, err := p.GetNetworkDriver()
		if err != nil {
			log.Errorf("failed to create driver for device %s; error: %+v\n", err, n.Name())
			return nil, err
		}

		if err = d.Open(); err != nil {
			log.V(1).Infof("%s - Cli not ready (%s) - waiting.", n.Name(), err)
			time.Sleep(time.Second * 2)
			continue
		}

		log.V(1).Infof("%s - Cli ready.", n.Name())
		return d, nil
	}
}

// BackToBackLoop returns a bool indicating if the node supports a single link
// connecting two ports on the same node. By default this is false.
func (n *Impl) BackToBackLoop() bool {
	return false
}

func GetNodeLinks(n *tpb.Node) ([]topologyv1.Link, error) {
	links := []topologyv1.Link{}
	for ifcName, ifc := range n.Interfaces {
		if ifcName == "eth0" {
			log.Infof("Found mgmt interface ignoring for Meshnet: %q", ifcName)
			continue
		}
		if ifc.PeerIntName == "" {
			return nil, fmt.Errorf("interface %q PeerIntName cannot be empty", ifcName)
		}
		if ifc.PeerName == "" {
			return nil, fmt.Errorf("interface %q PeerName cannot be empty", ifcName)
		}
		links = append(links, topologyv1.Link{
			UID:       int(ifc.Uid),
			LocalIntf: ifcName,
			PeerIntf:  ifc.PeerIntName,
			PeerPod:   ifc.PeerName,
			LocalIP:   "",
			PeerIP:    "",
			MTU:       int(ifc.Mtu),
		})
	}
	return links, nil
}
