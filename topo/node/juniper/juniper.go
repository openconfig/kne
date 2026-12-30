// Juniper cPTX for KNE
// Copyright (c) Juniper Networks, Inc., 2021. All rights reserved.

package juniper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	tpb "github.com/openconfig/kne/proto/topo"
	"github.com/openconfig/kne/topo/node"
	scraplinetwork "github.com/scrapli/scrapligo/driver/network"
	scrapliopts "github.com/scrapli/scrapligo/driver/options"
	scrapliutil "github.com/scrapli/scrapligo/util"
	scraplicfg "github.com/scrapli/scrapligocfg"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	log "k8s.io/klog/v2"
	"k8s.io/utils/pointer"
)

// ErrIncompatibleCliConn raised when an invalid scrapligo cli transport type is found.
var ErrIncompatibleCliConn = errors.New("incompatible cli connection in use")

var (
	// For committing a very large config
	scrapliOperationTimeout = 300 * time.Second
	// Wait for PKI cert infra
	certGenTimeout = 15 * time.Minute
	// Time between polls
	certGenRetrySleep = 5 * time.Second
	// Wait for config mode
	configModeTimeout = 15 * time.Minute
	// Time between polls - config mode
	configModeRetrySleep = 5 * time.Second
	// Default gRPC port
	defaultGrpcPort = uint32(9339)

	defaultNCPTXConstraints = node.Constraints{
		CPU:    "4000m", // 4000 milliCPUs
		Memory: "4Gi",   // 4 GB RAM
	}

	defaultCPTXConstraints = node.Constraints{
		CPU:    "8000m", // 8000 milliCPUs
		Memory: "8Gi",   // 8 GB RAM
	}
)

const (
	scrapliPlatformName = "juniper_junos"
	ModelNCPTX          = "ncptx"
	ModelCPTX           = "cptx"
)

var (
	defaultNode = tpb.Node{
		Name: "default_ncptx_node",
		Services: map[uint32]*tpb.Service{
			443: {
				Names:  []string{"ssl"},
				Inside: 443,
			},
			22: {
				Names:  []string{"ssh"},
				Inside: 22,
			},
			9339: {
				Names:  []string{"gnmi", "gnoi", "gnsi"},
				Inside: 9339,
			},
			9340: {
				Names:  []string{"gribi"},
				Inside: 9340,
			},
			9559: {
				Names:  []string{"p4rt"},
				Inside: 9559,
			},
		},
		Constraints: map[string]string{
			"cpu":    defaultNCPTXConstraints.CPU,
			"memory": defaultNCPTXConstraints.Memory,
		},
		Os:    "evo",
		Model: ModelNCPTX,
		Labels: map[string]string{
			"vendor":              tpb.Vendor_JUNIPER.String(),
			"model":               ModelNCPTX,
			"os":                  "evo",
			node.OndatraRoleLabel: node.OndatraRoleDUT,
		},
		Config: &tpb.Config{
			EntryCommand: fmt.Sprintf("kubectl exec -it %s -- cli", "default_ncptx_node"),
			ConfigPath:   "/home/evo/configdisk",
			ConfigFile:   "juniper.conf",
			Image:        "ncptx:latest",
			Cert: &tpb.CertificateCfg{
				Config: &tpb.CertificateCfg_SelfSigned{
					SelfSigned: &tpb.SelfSignedCertCfg{
						CertName: "grpc-server-cert",
						KeyName:  "my_key",
						KeySize:  2048,
					},
				},
			},
			Command: []string{"/sbin/cevoCntrEntryPoint"},
			Env: map[string]string{
				"JUNOS_EVOLVED_CONTAINER": "1",
				"CPTX_CHANNELIZED":        "1",
			},
		},
	}
)

func New(nodeImpl *node.Impl) (node.Node, error) {
	if nodeImpl == nil {
		return nil, fmt.Errorf("nodeImpl cannot be nil")
	}
	if nodeImpl.Proto == nil {
		return nil, fmt.Errorf("nodeImpl.Proto cannot be nil")
	}
	cfg := defaults(nodeImpl.Proto)
	nodeImpl.Proto = cfg
	n := &Node{
		Impl: nodeImpl,
	}
	if err := n.FixInterfaces(); err != nil {
		return nil, err
	}
	return n, nil
}

type Node struct {
	*node.Impl
	cliConn *scraplinetwork.Driver

	// scrapli options used in testing
	testOpts []scrapliutil.Option
}

// Add validations for interfaces the node provides
var (
	_ node.Certer       = (*Node)(nil)
	_ node.ConfigPusher = (*Node)(nil)
	_ node.Resetter     = (*Node)(nil)
)

// SpawnCLIConn spawns a CLI connection towards a Network OS using `kubectl exec` terminal and ensures CLI is ready
// to accept inputs.
// scrapligo options can be provided to this function for a caller to modify scrapligo platform.
// For example, mock transport can be set via options
func (n *Node) SpawnCLIConn() error {
	opts := []scrapliutil.Option{
		scrapliopts.WithAuthBypass(),
		scrapliopts.WithTimeoutOps(scrapliOperationTimeout),
	}

	// add options defined in test package
	opts = append(opts, n.testOpts...)

	opts = n.PatchCLIConnOpen("kubectl", []string{"cli"}, opts)

	var err error
	n.cliConn, err = n.GetCLIConn(scrapliPlatformName, opts)

	return err
}

// DefaultNodeConstraints returns default node constraints for Juniper.
// If the model for cptx is specified correctly it returns defaults for cptx.
// Otherwise, it returns defaults for ncptx by default.
func (n *Node) DefaultNodeConstraints() node.Constraints {
	if n.Impl == nil || n.Impl.Proto == nil {
		return defaultNCPTXConstraints
	}
	switch n.GetProto().Model {
	case ModelCPTX:
		return defaultCPTXConstraints
	default:
	}

	return defaultNCPTXConstraints
}

// Returns config required to configure gRPC service
func (n *Node) GRPCConfig() []string {
	port := defaultGrpcPort
	for _, service := range n.GetProto().GetServices() {
		if service.GetName() == "gnmi" {
			port = service.GetInside()
		}
	}
	certName := "grpc-server-cert"
	if selfSigned := n.Proto.GetConfig().GetCert().GetSelfSigned(); selfSigned != nil && selfSigned.GetCertName() != "" {
		certName = selfSigned.GetCertName()
	}
	log.Infof("gNMI Port %d, certName %s", port, certName)
	return []string{
		"set system services http servers server grpc-server-9339",
		fmt.Sprintf("set system services http servers server grpc-server-9339 port %d", port),
		"set system services http servers server grpc-server-9339 grpc gnmi",
		"set system services http servers server grpc-server-9339 grpc gnoi",
		"set system services http servers server grpc-server-9339 grpc gnsi",
		fmt.Sprintf("set system services http servers server grpc-server-9339 tls local-certificate %s", certName),
		"set system services http servers server grpc-server-9339 listen-address 0.0.0.0",
		"set system services http servers server grpc-server-9339 grpc all-grpc max-connections 300",
		"set system services http servers server grpc-server-9340",
		"set system services http servers server grpc-server-9340 port 9340",
		"set system services http servers server grpc-server-9340 grpc gribi",
		fmt.Sprintf("set system services http servers server grpc-server-9340 tls local-certificate %s", certName),
		"set system services http servers server grpc-server-9340 listen-address 0.0.0.0",
		"set system services http servers server grpc-server-9340 grpc all-grpc max-connections 300",
		"set system services http servers server grpc-server-9559",
		"set system services http servers server grpc-server-9559 port 9559",
		"set system services http servers server grpc-server-9559 grpc p4",
		fmt.Sprintf("set system services http servers server grpc-server-9559 tls local-certificate %s", certName),
		"set system services http servers server grpc-server-9559 listen-address 0.0.0.0",
		"set system services http servers server grpc-server-9559 grpc all-grpc max-connections 300",
		"commit",
	}
}

var junosErrorRegex = regexp.MustCompile(`(?im)(\berror:|\bcommit error\b|\bsyntax error\b)`)

func isJunosError(result string) bool {
	return junosErrorRegex.MatchString(result)
}

// Waits and retries until CLI config mode is up and config is applied
func (n *Node) waitConfigInfraReadyAndPushConfigs(configs []string) error {
	log.Infof("Waiting for config to be pushed (timeout: %v) node %s", configModeTimeout, n.Name())
	start := time.Now()
	for time.Since(start) < configModeTimeout {
		multiresp, err := n.cliConn.SendConfigs(configs)
		if err != nil {
			if strings.Contains(err.Error(), "errPrivilegeError") || strings.Contains(err.Error(), "errTimeoutError") {
				log.Infof("Config mode not ready. Retrying in %v. Node %s, Resp %v", configModeRetrySleep, n.Name(), err)
			} else {
				return fmt.Errorf("failed pushing configs: %v", err)
			}
		} else {
			for _, resp := range multiresp.Responses {
				if resp.Failed != nil {
					return resp.Failed
				}
				if strings.Contains(resp.Result, "commit complete") {
					log.Infof("Config mode ready. Config commit done. Node %s", n.Name())
					return nil
				}
				if isJunosError(resp.Result) {
					log.Infof("Config mode not ready. Retrying in %v. Node %s Response %s", configModeRetrySleep, n.Name(), multiresp.JoinedResult())
				}
			}
		}
		time.Sleep(configModeRetrySleep)
	}

	return fmt.Errorf("failed sending configs")
}

// validCertNameRegexp defines the allowed characters in a certificate name.
var validCertNameRegexp = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Waits and retries until Cert infra is up and certs are applied
func (n *Node) waitCertInfraReadyAndPushCert() error {
	selfSigned := n.Proto.GetConfig().GetCert().GetSelfSigned()
	certName := selfSigned.GetCertName()
	if !validCertNameRegexp.MatchString(certName) {
		return fmt.Errorf("invalid cert name %q: must match %s", certName, validCertNameRegexp.String())
	}
	commands := []string{
		fmt.Sprintf("request security pki generate-key-pair certificate-id %s", certName),
		fmt.Sprintf("request security pki local-certificate generate-self-signed certificate-id %s "+
			"subject CN=abc domain-name google.com ip-address 1.2.3.4 email example@google.com",
			certName),
	}

	log.Infof("Waiting for certificates to be pushed (timeout: %v) node %s", certGenTimeout, n.Name())
	start := time.Now()
	for time.Since(start) < certGenTimeout {
		multiresp, err := n.cliConn.SendCommands(commands)
		if err != nil {
			return fmt.Errorf("failed sending generate-self-signed commands: %v", err)
		}
		if len(multiresp.Responses) < len(commands) {
			log.Infof("Incomplete response count from device. Retrying in %v. Node %s", certGenRetrySleep, n.Name())
			time.Sleep(certGenRetrySleep)
			continue
		}
		hasError := false
		for _, resp := range multiresp.Responses {
			if resp.Failed != nil {
				return resp.Failed
			}
			if isJunosError(resp.Result) && !strings.Contains(strings.ToLower(resp.Result), "already exists") {
				hasError = true
				log.Infof("Cert infra isn't ready. Retrying in %v. Node %s Response %s", certGenRetrySleep, n.Name(), multiresp.JoinedResult())
				break
			}
		}

		// Dynamically locate the response for the generate-self-signed command
		var certGenResult string
		for i, cmd := range commands {
			if strings.Contains(cmd, "generate-self-signed") && i < len(multiresp.Responses) {
				certGenResult = multiresp.Responses[i].Result
				break
			}
		}

		certGenSuccess := strings.Contains(strings.ToLower(certGenResult), "successfully") || strings.Contains(strings.ToLower(certGenResult), "already exists")

		if !hasError && certGenSuccess {
			log.Infof("Cert Infra ready. Configured Certs. Node %s, Response %s", n.Name(), multiresp.JoinedResult())
			return nil
		}
		time.Sleep(certGenRetrySleep)
	}

	return fmt.Errorf("failed sending generate-self-signed commands")
}

// GenerateSelfSigned generates a self-signed TLS certificate using Junos PKI
func (n *Node) GenerateSelfSigned(ctx context.Context) error {
	if n.KubeClient == nil {
		return errors.New("kubeclient is nil")
	}
	selfSigned := n.Proto.GetConfig().GetCert().GetSelfSigned()
	if selfSigned == nil {
		log.Infof("%s - no cert config", n.Name())
		return nil
	}
	certName := selfSigned.GetCertName()
	if !validCertNameRegexp.MatchString(certName) {
		return fmt.Errorf("invalid cert name %q: must match %s", certName, validCertNameRegexp.String())
	}
	log.Infof("%s - generating self signed certs", n.Name())
	log.Infof("%s - waiting for pod to be running", n.Name())
	pod, err := n.KubeClient.CoreV1().Pods(n.Namespace).Get(ctx, n.Name(), metav1.GetOptions{})
	if err == nil && pod.Status.Phase == corev1.PodRunning {
		log.Infof("%s - pod already running.", n.Name())
	} else {
		w, err := n.KubeClient.CoreV1().Pods(n.Namespace).Watch(ctx, metav1.ListOptions{
			FieldSelector: fields.SelectorFromSet(
				fields.Set{metav1.ObjectNameField: n.Name()},
			).String(),
		})
		if err != nil {
			return err
		}
		defer w.Stop()
		var running bool
		for e := range w.ResultChan() {
			p, ok := e.Object.(*corev1.Pod)
			if !ok {
				continue
			}
			if p.Status.Phase == corev1.PodRunning {
				running = true
				break
			}
		}
		if !running {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%s - watch closed before pod reached running phase", n.Name())
		}
		log.Infof("%s - pod running.", n.Name())
	}

	if err := n.SpawnCLIConn(); err != nil {
		return err
	}

	if !n.cliConn.Transport.IsAlive() {
		return errors.New("scrapligo device driver not open")
	}

	// wait for cert infra to be ready and push certs
	if err := n.waitCertInfraReadyAndPushCert(); err != nil {
		return err
	}

	// Send gRPC config
	if err := n.waitConfigInfraReadyAndPushConfigs(n.GRPCConfig()); err != nil {
		return fmt.Errorf("failed sending grpc config commands - self-signed-cert: %v", err)
	}

	log.Infof("%s - finished cert generation", n.Name())

	return n.cliConn.Close()
}

func (n *Node) ConfigPush(ctx context.Context, r io.Reader) error {
	log.Infof("%s - pushing config", n.Name())

	cfg, err := io.ReadAll(r)
	cfgs := string(cfg)

	if len(cfgs) == 0 {
		log.Infof("%s - empty config! not pushing", n.Name())
		return nil
	}

	log.V(1).Info(cfgs)

	if err != nil {
		return err
	}

	err = n.SpawnCLIConn()
	if err != nil {
		return err
	}

	defer n.cliConn.Close()

	// use a static candidate file name for test transport
	var candidateConfigFile string
	if len(n.testOpts) != 0 {
		candidateConfigFile = "scrapli_cfg_testing"
	}

	c, err := scraplicfg.NewCfg(
		n.cliConn,
		"juniper_junos",
		scraplicfg.WithCandidateName(candidateConfigFile),
	)
	if err != nil {
		return err
	}

	err = c.Prepare()
	if err != nil {
		return err
	}

	resp, err := c.LoadConfig(
		cfgs,
		false, // load merge
	)
	if err != nil {
		return err
	}
	if resp.Failed != nil {
		return resp.Failed
	}

	resp, err = c.CommitConfig()
	if err != nil {
		return err
	}
	if resp.Failed != nil {
		return resp.Failed
	}

	log.Infof("%s - finished config push", n.Name())

	return nil
}

func (n *Node) ResetCfg(ctx context.Context) error {
	log.Infof("%s - resetting config", n.Name())

	err := n.SpawnCLIConn()
	if err != nil {
		return err
	}

	defer n.cliConn.Close()

	cfgs := []string{
		// override the current one with the factory config passed via KNE
		"load override /var/vmguest/config/juniper.conf",
		"commit",
	}
	multiresp, err := n.cliConn.SendConfigs(cfgs)
	if err != nil {
		return err
	}
	for _, resp := range multiresp.Responses {
		if resp.Failed != nil {
			return resp.Failed
		}
		if strings.Contains(resp.Result, "error:") {
			return fmt.Errorf("failed sending config-reset commands: %s", multiresp.JoinedResult())
		}
	}

	// Reset applies factory config which doesn't contain gRPC config
	// send gRPC config
	grpcConfigs := n.GRPCConfig()
	multiresp, err = n.cliConn.SendConfigs(grpcConfigs)
	if err != nil {
		return err
	}
	for _, resp := range multiresp.Responses {
		if resp.Failed != nil {
			return resp.Failed
		}
		if strings.Contains(resp.Result, "error:") {
			return fmt.Errorf("failed sending gRPC commands: %s", multiresp.JoinedResult())
		}
	}

	log.Infof("%s - finished resetting config", n.Name())
	return nil
}

func (n *Node) Create(ctx context.Context) error {
	log.Infof("Creating cPTX node resource %s model %s", n.Name(), n.Proto.Model)

	hpd := corev1.HostPathDirectory
	pb := n.Proto
	initContainerImage := pb.Config.InitImage
	if initContainerImage == "" {
		initContainerImage = node.DefaultInitContainerImage
	}

	// downward api - pass some useful values to container
	if cpuLimit, ok := pb.Config.Env["CPTX_CPU_LIMIT"]; ok && cpuLimit != "" {
		pb.Constraints["cpu"] = cpuLimit
	} else {
		pb.Config.Env["CPTX_CPU_LIMIT"] = pb.Constraints["cpu"]
	}
	if memoryLimit, ok := pb.Config.Env["CPTX_MEMORY_LIMIT"]; ok && memoryLimit != "" {
		pb.Constraints["memory"] = memoryLimit
	} else {
		pb.Config.Env["CPTX_MEMORY_LIMIT"] = pb.Constraints["memory"]
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: n.Name(),
			Labels: map[string]string{
				"app":  n.Name(),
				"topo": n.Namespace,
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:            n.Name(),
				Image:           pb.Config.Image,
				Command:         pb.Config.Command,
				Args:            pb.Config.Args,
				Env:             node.ToEnvVar(pb.Config.Env),
				Resources:       node.ToResourceRequirements(pb.Constraints),
				ImagePullPolicy: "IfNotPresent",
				ReadinessProbe:  node.ServiceReadinessProbe(pb),
				SecurityContext: &corev1.SecurityContext{
					Privileged: pointer.Bool(true),
					RunAsUser:  pointer.Int64(0),
					Capabilities: &corev1.Capabilities{
						Add: []corev1.Capability{"SYS_ADMIN", "NET_ADMIN"},
					},
					SeccompProfile: &corev1.SeccompProfile{
						Type: "Unconfined",
					},
				},
				VolumeMounts: []corev1.VolumeMount{
					{
						Name:      fmt.Sprintf("%s-run-mount", pb.Name),
						ReadOnly:  false,
						MountPath: "/run",
					},
					{
						Name:      fmt.Sprintf("%s-tmp-mount", pb.Name),
						ReadOnly:  false,
						MountPath: "/tmp",
					},
					{
						Name:      fmt.Sprintf("%s-dev-shm-mount", pb.Name),
						ReadOnly:  false,
						MountPath: "/dev/shm",
					},
					{
						Name:      fmt.Sprintf("%s-cgroup-mount", pb.Name),
						ReadOnly:  false,
						MountPath: "/sys/fs/cgroup",
					},
				},
			}},
			Volumes: []corev1.Volume{
				{
					Name: fmt.Sprintf("%s-run-mount", pb.Name),
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{
							Medium: "Memory",
						},
					},
				},
				{
					Name: fmt.Sprintf("%s-tmp-mount", pb.Name),
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{
							Medium: "Memory",
						},
					},
				},
				{
					Name: fmt.Sprintf("%s-dev-shm-mount", pb.Name),
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{
							Medium:    "Memory",
							SizeLimit: resource.NewQuantity(2*1024*1024*1024, resource.BinarySI),
						},
					},
				},
				{
					Name: fmt.Sprintf("%s-cgroup-mount", pb.Name),
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/sys/fs/cgroup",
							Type: &hpd,
						},
					},
				},
			},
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

	configFile := pb.Config.ConfigFile
	if configFile == "" {
		configFile = "juniper.conf"
	}
	configDstPath := "/config-dst"
	configSrcPath := "/config-src"
	initScript := fmt.Sprintf(`
/entrypoint.sh "$1" "$2"
mkdir -p %[1]s
if [ -f %[2]s/%[3]s ]; then
  cp %[2]s/%[3]s %[1]s/%[3]s
else
  cat << 'EOF' > %[1]s/%[3]s
system {
    root-authentication {
        encrypted-password "$6$7uA5z8vs$cmHIvL0aLU4ioWAHPR0PLeU/mJj.JO/5pQVQoqRlInK3fJNTLYLhwiDi.Q6gHhltSB3S1P/.raEsuDSH7akcJ/";
    }
    services {
        ssh {
            root-login allow;
        }
    }
}
EOF
fi
IP4=$(ip -4 addr show dev eth0 2>/dev/null | awk '/inet /{print $2}' | head -n1)
GW4=$(ip -4 route show default 2>/dev/null | awk '{print $3}' | head -n1)
if [ -n "$IP4" ]; then
  if grep -q "FXP0ADDR" %[1]s/%[3]s; then
    sed -i "s|FXP0ADDR|$IP4|g" %[1]s/%[3]s
  elif ! grep -q "re0:mgmt-0" %[1]s/%[3]s; then
    cat << EOF >> %[1]s/%[3]s
interfaces {
    re0:mgmt-0 {
        unit 0 {
            family inet {
                address $IP4;
            }
        }
    }
}
EOF
  fi
fi
if [ -n "$GW4" ]; then
  cat << EOF >> %[1]s/%[3]s
routing-options {
    static {
        route 0.0.0.0/0 next-hop $GW4;
    }
}
EOF
fi
IP6=$(ip -6 addr show dev eth0 2>/dev/null | awk '/inet6 /{print $2}' | grep -v '^fe80' | head -n1)
GW6=$(ip -6 route show default 2>/dev/null | awk '{print $3}' | head -n1)
if [ -n "$IP6" ]; then
  if ! grep -q "family inet6" %[1]s/%[3]s; then
    cat << EOF >> %[1]s/%[3]s
interfaces {
    re0:mgmt-0 {
        unit 0 {
            family inet6 {
                address $IP6;
            }
        }
    }
}
EOF
  fi
fi
if [ -n "$GW6" ]; then
  cat << EOF >> %[1]s/%[3]s
routing-options {
    rib inet6.0 {
        static {
            route ::/0 next-hop $GW6;
        }
    }
}
EOF
fi
`, configDstPath, configSrcPath, configFile)

	var initVolumeMounts []corev1.VolumeMount
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: node.ConfigVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	})
	initVolumeMounts = append(initVolumeMounts, corev1.VolumeMount{
		Name:      node.ConfigVolumeName,
		MountPath: configDstPath,
	})
	vm := corev1.VolumeMount{
		Name:      node.ConfigVolumeName,
		MountPath: pb.Config.ConfigPath + "/" + configFile,
		SubPath:   configFile,
		ReadOnly:  true,
	}
	for i := range pod.Spec.Containers {
		pod.Spec.Containers[i].VolumeMounts = append(pod.Spec.Containers[i].VolumeMounts, vm)
	}

	if vol, err := n.CreateConfig(ctx); err != nil {
		return err
	} else if vol != nil {
		vol.Name = node.ConfigSrcVolumeName
		pod.Spec.Volumes = append(pod.Spec.Volumes, *vol)
		initVolumeMounts = append(initVolumeMounts, corev1.VolumeMount{
			Name:      node.ConfigSrcVolumeName,
			MountPath: configSrcPath,
			ReadOnly:  true,
		})
	}

	pod.Spec.InitContainers = []corev1.Container{{
		Name:    fmt.Sprintf("init-%s", n.Name()),
		Image:   initContainerImage,
		Command: []string{"/bin/sh", "-c"},
		Args: []string{
			initScript,
			"init",
			fmt.Sprintf("%d", len(pb.GetInterfaces())+1),
			fmt.Sprintf("%d", pb.GetConfig().Sleep),
		},
		ImagePullPolicy: "IfNotPresent",
		VolumeMounts:    initVolumeMounts,
	}}

	sPod, err := n.KubeClient.CoreV1().Pods(n.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create pod for %q: %w", pb.Name, err)
	}
	log.V(1).Infof("Pod created:\n%+v\n", sPod)
	log.Infof("Created cPTX node resource %s pod model %s", n.Name(), n.Proto.Model)
	if err := n.CreateService(ctx); err != nil {
		return err
	}
	log.Infof("Created cPTX node resource %s services", n.Name())
	return nil
}

// mergeEnvDefaults copies each key/value from defaults into env when the key is
// not already present in env. This lets caller-provided env vars (e.g. from a
// featureprofiles textproto) take precedence while still receiving any default
// env vars they did not explicitly override.
func mergeEnvDefaults(env, defaults map[string]string) {
	for k, v := range defaults {
		if _, ok := env[k]; !ok {
			env[k] = v
		}
	}
}

func defaults(pb *tpb.Node) *tpb.Node {
	defaultNodeClone := proto.Clone(&defaultNode).(*tpb.Node)
	if pb == nil {
		pb = &tpb.Node{
			Name: defaultNodeClone.Name,
		}
	}
	if pb.Model == "" {
		pb.Model = defaultNodeClone.Model
	}
	if pb.Os == "" {
		pb.Os = defaultNodeClone.Os
	}
	if pb.Config == nil {
		pb.Config = &tpb.Config{}
	}
	switch pb.Model {
	case ModelNCPTX:
		if pb.Constraints == nil {
			pb.Constraints = defaultNodeClone.Constraints
		}
		if pb.Constraints["cpu"] == "" {
			pb.Constraints["cpu"] = defaultNCPTXConstraints.CPU
		}
		if pb.Constraints["memory"] == "" {
			pb.Constraints["memory"] = defaultNCPTXConstraints.Memory
		}
		if len(pb.Config.GetCommand()) == 0 {
			pb.Config.Command = defaultNodeClone.Config.Command
		}
		if pb.Config.Image == "" {
			pb.Config.Image = defaultNodeClone.Config.Image
		}
	default:
		if pb.Constraints == nil {
			pb.Constraints = map[string]string{}
		}
		if pb.Constraints["cpu"] == "" {
			pb.Constraints["cpu"] = defaultCPTXConstraints.CPU
		}
		if pb.Constraints["memory"] == "" {
			pb.Constraints["memory"] = defaultCPTXConstraints.Memory
		}
		if len(pb.Config.GetCommand()) == 0 {
			pb.Config.Command = []string{
				"/entrypoint.sh",
			}
		}
		if pb.Config.Image == "" {
			pb.Config.Image = "cptx:latest"
		}
	}
	if pb.Services == nil {
		pb.Services = defaultNodeClone.Services
	}
	if pb.Config.Cert == nil {
		pb.Config.Cert = defaultNodeClone.Config.Cert
	}
	if pb.Config.Env == nil {
		pb.Config.Env = map[string]string{}
	}
	mergeEnvDefaults(pb.Config.Env, defaultNodeClone.Config.Env)
	// CPTX_CHANNELIZED defaults to "1" (supplied via the default env map above).
	// If the textproto sets it to anything other than "1", drop it entirely so it
	// is not passed into the container.
	if pb.Config.Env["CPTX_CHANNELIZED"] != "1" {
		delete(pb.Config.Env, "CPTX_CHANNELIZED")
	}
	if pb.Config.EntryCommand == "" {
		pb.Config.EntryCommand = fmt.Sprintf("kubectl exec -it %s -- cli", pb.Name)
	}
	if pb.Config.ConfigPath == "" {
		pb.Config.ConfigPath = "/home/evo/configdisk"
	}
	if pb.Config.ConfigFile == "" {
		pb.Config.ConfigFile = "juniper.conf"
	}
	if pb.Labels == nil {
		pb.Labels = map[string]string{}
	}
	if pb.Labels["vendor"] == "" {
		pb.Labels["vendor"] = defaultNodeClone.Labels["vendor"]
	}
	if pb.Labels["model"] == "" {
		pb.Labels["model"] = pb.Model
	}
	if pb.Labels["os"] == "" {
		pb.Labels["os"] = pb.Os
	}
	if pb.Labels[node.OndatraRoleLabel] == "" {
		pb.Labels[node.OndatraRoleLabel] = defaultNodeClone.Labels[node.OndatraRoleLabel]
	}
	return pb
}

// MapEthInterfaceToJuniperPort maps an ethN interface using the CPTX_COSIM model
// (BX or BT) and the requested channelized mode. It does not access KNE or a device.
func MapEthInterfaceToJuniperPort(cosim string, channelized bool, ethInterface string) (string, error) {
	cosim = strings.ToUpper(strings.TrimSpace(cosim))
	if cosim != "BX" && cosim != "BT" {
		return "", fmt.Errorf("unsupported CPTX_COSIM value %q: want BX or BT", cosim)
	}
	if !strings.HasPrefix(ethInterface, "eth") {
		return "", fmt.Errorf("invalid eth interface %q: want ethN", ethInterface)
	}

	interfaceNumber, err := strconv.Atoi(strings.TrimPrefix(ethInterface, "eth"))
	if err != nil {
		return "", fmt.Errorf("invalid eth interface %q: %w", ethInterface, err)
	}

	if !channelized {
		var firstInterface, lastInterface int
		switch cosim {
		case "BX":
			firstInterface, lastInterface = 5, 40
		case "BT":
			firstInterface, lastInterface = 5, 16
		}
		if interfaceNumber < firstInterface || interfaceNumber > lastInterface {
			return "", fmt.Errorf("interface %q is outside the %s unchannelized range eth%d..eth%d", ethInterface, cosim, firstInterface, lastInterface)
		}
		return fmt.Sprintf("et-0/0/%d", interfaceNumber-firstInterface), nil
	}

	var port, channel int
	switch cosim {
	case "BX":
		if interfaceNumber < 5 || interfaceNumber > 292 {
			return "", fmt.Errorf("interface %q is outside the BX channelized range eth5..eth292", ethInterface)
		}
		zeroBasedInterface := interfaceNumber - 5
		port, channel = zeroBasedInterface/8, zeroBasedInterface%8
	case "BT":
		switch {
		case interfaceNumber >= 5 && interfaceNumber <= 36:
			zeroBasedInterface := interfaceNumber - 5
			port, channel = zeroBasedInterface/8, zeroBasedInterface%8
		case interfaceNumber >= 37 && interfaceNumber <= 40:
			port, channel = 4, interfaceNumber-37
		case interfaceNumber >= 41 && interfaceNumber <= 44:
			port, channel = 6, interfaceNumber-41
		case interfaceNumber >= 45 && interfaceNumber <= 76:
			zeroBasedInterface := interfaceNumber - 45
			port, channel = 8+zeroBasedInterface/8, zeroBasedInterface%8
		default:
			return "", fmt.Errorf("interface %q is outside the BT channelized ranges", ethInterface)
		}
	}
	return fmt.Sprintf("et-0/0/%d:%d", port, channel), nil
}

// FixInterfaces derives Juniper interface names from the topology's Linux interface keys.
func (n *Node) FixInterfaces() error {
	interfaces := n.GetProto().GetInterfaces()
	ethInterfaces := make([]string, 0, len(interfaces))
	for ethInterface := range interfaces {
		if strings.HasPrefix(ethInterface, "eth") {
			ethInterfaces = append(ethInterfaces, ethInterface)
		}
	}
	sort.Strings(ethInterfaces)

	cosim := n.GetProto().GetConfig().GetEnv()["CPTX_COSIM"]
	if strings.TrimSpace(cosim) == "" {
		cosim = "BT"
	}
	for _, ethInterface := range ethInterfaces {
		interfaceNumber, err := strconv.Atoi(strings.TrimPrefix(ethInterface, "eth"))
		if err != nil {
			return fmt.Errorf("invalid eth interface %q: %w", ethInterface, err)
		}
		if interfaceNumber < 5 {
			continue
		}
		juniperInterface, err := MapEthInterfaceToJuniperPort(cosim, n.isChannelized(), ethInterface)
		if err != nil {
			return fmt.Errorf("failed to map interface %q: %w", ethInterface, err)
		}
		interfaces[ethInterface].Name = juniperInterface
	}
	return nil
}

// isChannelized reports whether channelized mode is enabled for this node.
func (n *Node) isChannelized() bool {
	return n.GetProto().GetConfig().GetEnv()["CPTX_CHANNELIZED"] == "1"
}

func init() {
	node.Vendor(tpb.Vendor_JUNIPER, New)
}
