package nokia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	npb "github.com/openconfig/kne/proto/nokia"
	tpb "github.com/openconfig/kne/proto/topo"
	"github.com/openconfig/kne/topo/node"
	scraplinetwork "github.com/scrapli/scrapligo/driver/network"
	scrapliopopts "github.com/scrapli/scrapligo/driver/opoptions"
	scrapliopts "github.com/scrapli/scrapligo/driver/options"
	scrapliutil "github.com/scrapli/scrapligo/util"
	srlinuxv1 "github.com/srl-labs/srl-controller/api/v1"
	"github.com/srl-labs/srlinux-scrapli"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	log "k8s.io/klog/v2"
)

const (
	scrapliPlatformName = "nokia_srl"
	// srl-controller v0.6.0+ creates a named checkpoint "initial" on node startup;
	// configuration reset is therefore done by reverting to this checkpoint.
	configResetCmd       = "/tools system configuration revert-checkpoint name initial"
	configResetCmdLegacy = "/tools system configuration checkpoint initial revert"
	pushCfgFile          = "/home/admin/kne-push-config"

	nokiaMgmtPIDName      = "sshd_config_mgmt"
	kneBinVolumeName      = "kne-bin"
	kneBinMountPath       = "/kne-bin"
	kneNetnsExecPath      = "/kne-bin/netns_exec"
	copyNetnsExecInitName = "copy-netns-exec"
	netnsExecImageEnv     = "KNE_NETNS_EXEC_IMAGE"
)

// DefaultNetnsExecImage is the optional KNE-owned init container image copied
// into Nokia SR Linux pods so sidecar containers transparently enter the
// srbase-mgmt network namespace without exposing netns plumbing in topo.proto.
// Left empty by default upstream; set KNE_NETNS_EXEC_IMAGE (or override this
// variable in downstream builds) to enable automatic netns injection.
var DefaultNetnsExecImage = ""

var (
	// ErrIncompatibleCliConn raised when an invalid scrapligo cli transport type is found.
	ErrIncompatibleCliConn = errors.New("incompatible cli connection in use")

	srlGVR = schema.GroupVersionResource{
		Group:    srlinuxv1.GroupVersion.Group,
		Version:  srlinuxv1.GroupVersion.Version,
		Resource: "srlinuxes",
	}

	defaultConstraints = node.Constraints{
		CPU:    "2000m", // 2000 milliCPUs
		Memory: "4Gi",   // 4 GB RAM
	}

	// echoArgEscaper prepares config for sr_cli's echo "..." redirection (not bash).
	echoArgEscaper = strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
	)
)

var (
	defaultNode = tpb.Node{
		Name: "default_srlinux_node",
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
				Inside: 57400,
			},
			9340: {
				Names:  []string{"gribi"},
				Inside: 57401,
			},
			9559: {
				Names:  []string{"p4rt"},
				Inside: 9559,
			},
		},
		Model: "ixrd2",
		Os:    "nokia_srlinux",
		Labels: map[string]string{
			"vendor":              tpb.Vendor_NOKIA.String(),
			node.OndatraRoleLabel: node.OndatraRoleDUT,
		},
		Config: &tpb.Config{
			Image:     "ghcr.io/nokia/srlinux:latest",
			InitImage: node.DefaultInitContainerImage,
		},
		Constraints: map[string]string{
			"cpu":    defaultConstraints.CPU,
			"memory": defaultConstraints.Memory,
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
	_ node.Resetter     = (*Node)(nil)
	_ node.ConfigPusher = (*Node)(nil)
)

// GenerateSelfSigned generates a self-signed TLS certificate using SR Linux tools command
// and creates an enclosing server profile.
func (n *Node) GenerateSelfSigned(ctx context.Context) error {
	selfSigned := n.Proto.GetConfig().GetCert().GetSelfSigned()
	if selfSigned == nil {
		log.Infof("%s - no cert config", n.Name())
		return nil
	}
	log.Infof("%s - generating self signed certs", n.Name())
	log.Infof("%s - waiting for pod to be ready", n.Name())
	w, err := n.KubeClient.CoreV1().Pods(n.Namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector: fields.SelectorFromSet(
			fields.Set{metav1.ObjectNameField: n.Name()},
		).String(),
	})
	if err != nil {
		return err
	}
	for e := range w.ResultChan() {
		p, ok := e.Object.(*corev1.Pod)
		if !ok {
			continue
		}
		if p.Status.Phase == corev1.PodRunning {
			var ready bool
			for _, cond := range p.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					ready = true
					break
				}
			}
			if ready {
				break
			}
		}
	}
	log.Infof("%s - pod ready.", n.Name())

	if err := n.SpawnCLIConn(); err != nil {
		return err
	}

	err = srlinux.AddSelfSignedServerTLSProfile(n.cliConn, selfSigned.CertName, false)
	if err != nil {
		return err
	}

	log.Infof("%s - finished cert generation", n.Name())

	return n.cliConn.Close()
}

// ConfigPush pushes config lines provided in r using scrapligo SendConfig
func (n *Node) ConfigPush(ctx context.Context, r io.Reader) error {
	log.Infof("%s - pushing config", n.Name())

	cfgBytes, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	// Escape for sr_cli's echo "..." redirection to pushCfgFile (not bash). Only \ and "
	// are escaped so the echo argument is not terminated early. Do not escape $ or
	// backticks—those bytes must land in kne-push-config unchanged (passwords, $aes$ keys).
	cfg := escapeConfig(cfgBytes)

	log.V(1).Infof("config to push:\n%s", cfg)

	err = n.SpawnCLIConn()
	if err != nil {
		return err
	}

	defer n.cliConn.Close()

	echoCmd := fmt.Sprintf("echo \"%s\" > %s", cfg, pushCfgFile)

	resp, err := n.cliConn.SendConfig(echoCmd,
		scrapliopopts.WithStopOnFailed(),
		scrapliopopts.WithEager(),
	)
	if err != nil {
		return err
	}

	if resp.Failed != nil {
		log.Infof("%s - failed saving config to file", n.Impl.Proto.Name)

		return resp.Failed
	}

	// load the config sourced from the pushed file
	mresp, err := n.cliConn.SendConfigs(
		[]string{"baseline update",
			"discard /",
			"source /home/admin/kne-push-config",
			"commit save"},
		scrapliopopts.WithStopOnFailed())
	if err != nil {
		return err
	}

	if mresp.Failed != nil {
		log.Infof("%s - failed config push", n.Impl.Proto.Name)

		return mresp.Failed
	}

	log.Infof("%s - finished pushing config", n.Name())

	return nil
}

// escapeConfig escapes \ and " for sr_cli's echo "..." argument in echoCmd.
func escapeConfig(cfgBytes []byte) string {
	return echoArgEscaper.Replace(string(cfgBytes))
}

// Create creates a Nokia SR Linux node by interfacing with srl-labs/srl-controller
func (n *Node) Create(ctx context.Context) error {
	log.Infof("Creating Srlinux node resource %s", n.Name())

	components, err := lineCards(n.GetProto())
	if err != nil {
		return fmt.Errorf("node %s: %w", n.Name(), err)
	}

	if _, err := n.CreateConfig(ctx); err != nil {
		return fmt.Errorf("node %s failed to create config-map %w", n.Name(), err)
	}
	log.Infof("Created SR Linux node %s configmap", n.Name())

	srl := &srlinuxv1.Srlinux{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Srlinux",
			APIVersion: "kne.srlinux.dev/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      n.Name(),
			Namespace: n.Namespace,
			Labels: map[string]string{
				"app":  n.Name(),
				"topo": n.Namespace,
			},
		},
		Spec: srlinuxv1.SrlinuxSpec{
			NumInterfaces: len(n.GetProto().GetInterfaces()),
			Config: &srlinuxv1.NodeConfig{
				Command:           n.GetProto().GetConfig().GetCommand(),
				Args:              n.GetProto().GetConfig().GetArgs(),
				Image:             n.GetProto().GetConfig().GetImage(),
				InitImage:         n.GetProto().GetConfig().GetInitImage(),
				Env:               n.GetProto().GetConfig().GetEnv(),
				EntryCommand:      n.GetProto().GetConfig().GetEntryCommand(),
				ConfigPath:        n.GetProto().GetConfig().GetConfigPath(),
				ConfigFile:        n.GetProto().GetConfig().GetConfigFile(),
				ConfigDataPresent: n.isConfigDataPresent(),
				Cert: &srlinuxv1.CertificateCfg{
					CertName:   n.GetProto().GetConfig().GetCert().GetSelfSigned().GetCertName(),
					KeyName:    n.GetProto().GetConfig().GetCert().GetSelfSigned().GetKeyName(),
					CommonName: n.GetProto().GetConfig().GetCert().GetSelfSigned().GetCommonName(),
					KeySize:    n.GetProto().GetConfig().GetCert().GetSelfSigned().GetKeySize(),
				},
				Sleep: n.GetProto().GetConfig().GetSleep(),
			},
			Constraints: n.GetProto().GetConstraints(),
			Model:       n.GetProto().GetModel(),
			Version:     n.GetProto().GetVersion(),
		},
	}
	srlMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(srl)
	if err != nil {
		return err
	}
	// spec.components is set on the unstructured object so that KNE does not depend on an
	// srl-controller API version that defines it.
	if len(components) > 0 {
		if err := unstructured.SetNestedSlice(srlMap, components, "spec", "components"); err != nil {
			return fmt.Errorf("node %s failed to set line cards: %w", n.Name(), err)
		}
	}
	effectiveCfg := applyNokiaMgmtNetns(n.GetProto().GetConfig(), resolveNetnsExecImage())
	hasSidecars, err := node.ApplySidecarPatchToUnstructured(srlMap, effectiveCfg)
	if err != nil {
		return fmt.Errorf("node %s failed to set sidecars: %w", n.Name(), err)
	}
	srlUnstructured := &unstructured.Unstructured{Object: srlMap}

	c, err := dynamic.NewForConfig(n.RestConfig)
	if err != nil {
		return err
	}

	created, err := c.Resource(srlGVR).Namespace(n.Namespace).Create(ctx, srlUnstructured, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	if len(components) > 0 {
		// Srlinux CRDs without spec.components prune the field instead of rejecting it.
		if _, found, _ := unstructured.NestedSlice(created.Object, "spec", "components"); !found {
			log.Warningf("Node %s: the installed srl-controller does not support spec.components, line cards %v are ignored", n.Name(), components)
		}
	}
	if hasSidecars && len(n.GetProto().GetConfig().GetSidecars()) > 0 {
		if _, found, _ := unstructured.NestedSlice(created.Object, "spec", "extraContainers"); !found {
			log.Warningf("Node %s: the installed srl-controller CRD does not support spec.extraContainers; sidecars were pruned", n.Name())
		}
	}

	// wait till srlinux pods are created in the cluster
	w, err := n.KubeClient.CoreV1().Pods(n.Namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector: fields.SelectorFromSet(fields.Set{metav1.ObjectNameField: n.Name()}).String(),
	})
	if err != nil {
		return err
	}
	for e := range w.ResultChan() {
		p, ok := e.Object.(*corev1.Pod)
		if !ok {
			continue
		}
		if p.Status.Phase == corev1.PodPending {
			break
		}
	}

	log.Infof("Created Srlinux resource: %s", n.Name())

	if err := n.CreateService(ctx); err != nil {
		return err
	}

	return err
}

func (n *Node) CreateConfig(ctx context.Context) (*corev1.Volume, error) {
	pb := n.Proto
	var data []byte
	switch v := pb.Config.GetConfigData().(type) {
	case *tpb.Config_File:
		var err error
		data, err = os.ReadFile(filepath.Join(n.BasePath, v.File))
		if err != nil {
			return nil, err
		}
	case *tpb.Config_Data:
		data = v.Data
	}
	if data != nil {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("%s-config", pb.Name),
			},
			Data: map[string]string{
				pb.Config.ConfigFile: string(data),
			},
		}
		sCM, err := n.KubeClient.CoreV1().ConfigMaps(n.Namespace).Create(ctx, cm, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		log.V(1).Infof("Server Config Map:\n%v\n", sCM)
	}
	return nil, nil
}

func (n *Node) DefaultNodeConstraints() node.Constraints {
	return defaultConstraints
}

func (n *Node) Delete(ctx context.Context) error {
	c, err := dynamic.NewForConfig(n.RestConfig)
	if err != nil {
		return err
	}
	if err := c.Resource(srlGVR).Namespace(n.Namespace).Delete(ctx, n.Name(), metav1.DeleteOptions{}); err != nil {
		return err
	}
	if err := n.DeleteService(ctx); err != nil {
		return err
	}
	if err := n.DeleteConfig(ctx); err != nil {
		return err
	}
	log.Infof("Deleted Srlinux node resource %s", n.Name())
	return nil
}

func defaults(pb *tpb.Node) *tpb.Node {
	defaultNodeClone := proto.Clone(&defaultNode).(*tpb.Node)
	if pb.Services == nil {
		pb.Services = defaultNodeClone.Services
	}
	if pb.Model == "" {
		pb.Model = defaultNodeClone.Model
	}
	if pb.Os == "" {
		pb.Os = defaultNodeClone.Os
	}
	if pb.Labels == nil {
		pb.Labels = map[string]string{}
	}
	if pb.Labels["vendor"] == "" {
		pb.Labels["vendor"] = tpb.Vendor_NOKIA.String()
	}
	if pb.Labels["model"] == "" {
		pb.Labels["model"] = pb.Model
	}
	if pb.Labels["os"] == "" {
		pb.Labels["os"] = pb.Os
	}
	if pb.Labels[node.OndatraRoleLabel] == "" {
		pb.Labels[node.OndatraRoleLabel] = node.OndatraRoleDUT
	}
	if pb.Config == nil {
		pb.Config = &tpb.Config{}
	}
	if pb.Config.Image == "" {
		pb.Config.Image = defaultNodeClone.Config.Image
	}
	if pb.Config.InitImage == "" {
		pb.Config.InitImage = defaultNodeClone.Config.InitImage
	}
	// SR Linux default name for config file is either config.json or config.cli.
	// This depends on the extension of the provided startup-config file.
	if pb.Config.ConfigFile == "" {
		ext := filepath.Ext(pb.Config.GetFile())
		if ext != ".json" {
			ext = ".cli"
		}

		pb.Config.ConfigFile = "config" + ext
	}
	if pb.Constraints == nil {
		pb.Constraints = map[string]string{}
	}
	if pb.Constraints["cpu"] == "" {
		pb.Constraints["cpu"] = defaultConstraints.CPU
	}
	if pb.Constraints["memory"] == "" {
		pb.Constraints["memory"] = defaultConstraints.Memory
	}
	return pb
}

// ResetCfg resets the config of the node by reverting to a named checkpoint "initial"
// that is created by srl-controller for each node. It tries the newer SR Linux
// revert-checkpoint syntax first and falls back to the legacy checkpoint revert
// syntax for older SR Linux releases.
func (n *Node) ResetCfg(ctx context.Context) (retErr error) {
	log.Infof("%s resetting config", n.Name())

	if err := n.SpawnCLIConn(); err != nil {
		return err
	}
	defer func() {
		if closeErr := n.cliConn.Close(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
	}()

	resp, err := n.cliConn.SendConfig(configResetCmd)
	if err != nil {
		return err
	}
	if resp.Failed == nil {
		log.Infof("%s - finished resetting config", n.Name())
		return nil
	}

	firstErr := resp.Failed
	log.Infof("%s - modern checkpoint revert failed (%v), trying legacy syntax", n.Name(), firstErr)

	resp, err = n.cliConn.SendConfig(configResetCmdLegacy)
	if err != nil {
		return fmt.Errorf("failed to reset config: %w (legacy fallback failed: %w)", firstErr, err)
	}
	if resp.Failed != nil {
		return fmt.Errorf("failed to reset config: %w (legacy fallback failed: %w)", firstErr, resp.Failed)
	}

	log.Infof("%s - finished resetting config", n.Name())
	return nil
}

// SpawnCLIConn spawns a CLI connection towards a Network OS using `kubectl exec` terminal and ensures CLI is ready
// to accept inputs.
// scrapligo options can be provided to this function for a caller to modify scrapligo platform.
// For example, mock transport can be set via options
func (n *Node) SpawnCLIConn() error {
	opts := []scrapliutil.Option{
		scrapliopts.WithAuthBypass(),
		// jacked up terminal width to allow for long strings
		// such as cert and key to not break the terminal
		scrapliopts.WithTermWidth(5000),
	}

	// add options defined in test package
	opts = append(opts, n.testOpts...)

	opts = n.PatchCLIConnOpen("kubectl", []string{"sr_cli", "-d"}, opts)

	var err error
	n.cliConn, err = n.GetCLIConn(scrapliPlatformName, opts)

	if err != nil {
		return err
	}

	return srlinux.WaitSRLMgmtSrvReady(context.TODO(), n.cliConn)
}

// isConfigDataPresent is a helper function that returns true
// if either a string blob or file with config was set in topo file
func (n *Node) isConfigDataPresent() bool {
	if n.GetProto().GetConfig().GetData() != nil || n.GetProto().GetConfig().GetFile() != "" {
		return true
	}

	return false
}

// ifaceSlotRE matches SR Linux interface names eX-Y and breakouts eX-Y-Z, capturing the slot X.
var ifaceSlotRE = regexp.MustCompile(`^e(\d+)-\d+(?:-\d+)?$`)

// modularModels maps the SR Linux models whose chassis accept more than one line card to their
// number of line card slots. SR Linux fails to start with a line card in a slot outside the chassis.
var modularModels = map[string]int64{
	"ixr6":   4,
	"ixr6e":  4,
	"ixr10":  8,
	"ixr10e": 8,
}

// lineCards returns the line cards to install in the node's chassis as Srlinux spec.components
// list entries. Components set in SRLinuxConfig vendor data are returned as-is. Otherwise, for
// modular models, one line card of the model's default type is installed per slot referenced by
// the node's interface names, ignoring slots outside the chassis. Nil is returned when no line cards are set or derived, or when
// only slot 1 is referenced, so the model's topology template is used unchanged.
func lineCards(pb *tpb.Node) ([]any, error) {
	if vendorData := pb.GetConfig().GetVendorData(); vendorData != nil {
		cfg := &npb.SRLinuxConfig{}
		if err := vendorData.UnmarshalTo(cfg); err != nil {
			return nil, fmt.Errorf("failed to unmarshal vendor data: %w", err)
		}
		if len(cfg.GetComponents()) > 0 {
			components := make([]any, 0, len(cfg.GetComponents()))
			for _, c := range cfg.GetComponents() {
				components = append(components, component(int64(c.GetSlot()), c.GetType()))
			}
			return components, nil
		}
	}

	maxSlot, ok := modularModels[pb.GetModel()]
	if !ok {
		return nil, nil
	}
	var slots []int64
	for name := range pb.GetInterfaces() {
		m := ifaceSlotRE.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		slot, err := strconv.ParseInt(m[1], 10, 32)
		if err != nil || slot < 1 {
			continue
		}
		if slot > maxSlot {
			log.Warningf("Node %s: ignoring line card slot %d of interface %s, model %s has %d slots", pb.GetName(), slot, name, pb.GetModel(), maxSlot)
			continue
		}
		if !slices.Contains(slots, slot) {
			slots = append(slots, slot)
		}
	}
	if len(slots) == 0 || (len(slots) == 1 && slots[0] == 1) {
		return nil, nil
	}
	slices.Sort(slots)
	components := make([]any, 0, len(slots))
	for _, slot := range slots {
		components = append(components, component(slot, ""))
	}
	return components, nil
}

// component returns a Srlinux spec.components list entry. An empty imm type is omitted so the
// controller uses the model's default line card.
func component(slot int64, imm string) map[string]any {
	c := map[string]any{"slot": slot}
	if imm != "" {
		c["type"] = imm
	}
	return c
}

// resolveNetnsExecImage returns the KNE-owned netns_exec init container image.
func resolveNetnsExecImage() string {
	if img := os.Getenv(netnsExecImageEnv); img != "" {
		return img
	}
	return DefaultNetnsExecImage
}

// applyNokiaMgmtNetns transparently injects Nokia SR Linux srbase-mgmt
// namespace plumbing (shareProcessNamespace, kne-bin emptyDir, copy-netns-exec
// init container, and /kne-bin/netns_exec sidecar command wrapper) internally
// inside KNE so users never have to declare netns init containers in topo.proto.
func applyNokiaMgmtNetns(cfg *tpb.Config, netnsExecImage string) *tpb.Config {
	if cfg == nil || len(cfg.GetSidecars()) == 0 || netnsExecImage == "" {
		return cfg
	}
	out := proto.Clone(cfg).(*tpb.Config)
	out.ShareProcessNamespace = true

	hasKneBinVol := false
	for _, v := range out.Volumes {
		if v.GetName() == kneBinVolumeName {
			hasKneBinVol = true
			break
		}
	}
	if !hasKneBinVol {
		out.Volumes = append(out.Volumes, &tpb.Volume{
			Name:     kneBinVolumeName,
			EmptyDir: true,
		})
	}

	hasCopyInit := false
	for _, ic := range out.InitContainers {
		if ic.GetName() == copyNetnsExecInitName {
			hasCopyInit = true
			break
		}
	}
	if !hasCopyInit {
		out.InitContainers = append(out.InitContainers, &tpb.Container{
			Name:    copyNetnsExecInitName,
			Image:   netnsExecImage,
			Command: []string{"/netns_exec", "--copy-to=" + kneNetnsExecPath},
			VolumeMounts: []*tpb.VolumeMount{
				{Name: kneBinVolumeName, MountPath: kneBinMountPath},
			},
		})
	}

	prefix := []string{kneNetnsExecPath, "--exec_in_proc_netns=" + nokiaMgmtPIDName, "--"}
	for _, sc := range out.Sidecars {
		hasMount := false
		for _, vm := range sc.VolumeMounts {
			if vm.GetName() == kneBinVolumeName {
				hasMount = true
				break
			}
		}
		if !hasMount {
			sc.VolumeMounts = append(sc.VolumeMounts, &tpb.VolumeMount{
				Name:      kneBinVolumeName,
				MountPath: kneBinMountPath,
				ReadOnly:  true,
			})
		}
		sc.Privileged = true
		if len(sc.Command) > 0 && sc.Command[0] != kneNetnsExecPath {
			sc.Command = append(append([]string{}, prefix...), sc.Command...)
		}
	}
	return out
}

func init() {
	node.Vendor(tpb.Vendor_NOKIA, New)
}
