package deploy

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/blang/semver"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/network"
	dclient "github.com/moby/moby/client"
	"github.com/openconfig/gnmi/errlist"
	metallbclientv1 "github.com/openconfig/kne/api/metallb/clientset/v1beta1"
	"github.com/openconfig/kne/cluster/kind"
	"github.com/openconfig/kne/cluster/kubeadm"
	"github.com/openconfig/kne/events"
	"github.com/openconfig/kne/exec/run"
	"github.com/openconfig/kne/load"
	"github.com/openconfig/kne/metrics"
	"github.com/openconfig/kne/pods"
	epb "github.com/openconfig/kne/proto/event"
	"github.com/openconfig/kne/topo/node"
	"github.com/pborman/uuid"
	metallbv1 "go.universe.tf/metallb/api/v1beta1"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	kversion "k8s.io/apimachinery/pkg/version"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
	log "k8s.io/klog/v2"
	"sigs.k8s.io/yaml"
)

const (
	defaultKubeadmImageRepository = "us-west1-docker.pkg.dev/kne-external/kne"
	defaultKubernetesVersion      = "v1.36.1"
	defaultKindNodeImage          = "kindest/node:v1.36.1"
)

var (
	setPIDMaxScript = filepath.Join(homedir.HomeDir(), "kne-internal", "set_pid_max.sh")
	pullRetryDelay  = time.Second
	poolRetryDelay  = 5 * time.Second
	// healthTimeout is how long a single component is given to become
	// healthy, measured from the moment that component finished deploying.
	//
	// This is deliberately generous.  Operator readiness is mostly a fixed
	// cost rather than noise, and reproduces closely between runs: MetalLB
	// has been measured at 69.15s and 69.25s on two separate deployments,
	// with Lemming at ~45s and IxiaTG at ~44s.  MetalLB therefore never fit
	// in a one minute budget; it simply was never held to one, because the
	// wait that matters happens inside its Deploy rather than in Healthy.
	// defaultDeployTimeout, not this, is the backstop against a deployment
	// that is truly stuck.
	healthTimeout = 3 * time.Minute
	// defaultDeployTimeout bounds the concurrent deployment of the ingress,
	// CNI and controllers as a whole.  It is a backstop for the cases the
	// per-component budgets cannot catch, such as a Deploy that hangs: those
	// run kubectl, which has no timeout of its own.
	defaultDeployTimeout = 10 * time.Minute

	execLookPath           = exec.LookPath
	kindSetupGARAccess     = kind.SetupGARAccess
	homeDir                = homedir.HomeDir
	kindLoadContainerImage = loadContainerImageWithFallback
	kindConfigDir          = node.DefaultConfigDir
)

type Cluster interface {
	Deploy(context.Context) error
	Delete() error
	Healthy() error
	GetName() string
	GetDockerNetworkResourceName() string
	Apply([]byte) error
}

type Ingress interface {
	Deploy(context.Context) error
	SetKClient(kubernetes.Interface)
	Healthy(context.Context) error
	SetRCfg(*rest.Config)
	SetDockerNetworkResourceName(string)
}

type CNI interface {
	Deploy(context.Context) error
	SetKClient(kubernetes.Interface)
	Healthy(context.Context) error
}

type Controller interface {
	Deploy(context.Context) error
	SetKClient(kubernetes.Interface)
	Healthy(context.Context) error
}

// A component is the part of Ingress, CNI and Controller that a deployment
// drives: bring yourself up, then report when you are ready.  Ingress, CNI and
// Controller all satisfy it, which lets them be deployed uniformly and
// concurrently.
type component interface {
	Deploy(context.Context) error
	Healthy(context.Context) error
}

type Deployment struct {
	Cluster     Cluster      `kne:"cluster"`
	Ingress     Ingress      `kne:"ingress"`
	CNI         CNI          `kne:"cni"`
	Controllers []Controller `kne:"controllers"`

	// If Progress is true then deployment status updates will be sent to
	// standard output.
	Progress bool

	// Timeout bounds the concurrent deployment of the ingress, CNI and
	// controllers.  It does not cover bringing up the cluster itself, which
	// happens first and is largely not interruptible.  If zero,
	// defaultDeployTimeout is used.
	Timeout time.Duration

	// If ReportUsage is true then anonymous usage metrics will be
	// published using Cloud PubSub.
	ReportUsage bool
	// ReportUsageProjectID is the ID of the GCP project the usage
	// metrics should be written to. This field is not used if
	// ReportUsage is unset. An empty string will result in the
	// default project being used.
	ReportUsageProjectID string
	// ReportUsageTopicID is the ID of the GCP PubSub topic the usage
	// metrics should be written to. This field is not used if
	// ReportUsage is unset. An empty string will result in the
	// default topic being used.
	ReportUsageTopicID string
}

func (d *Deployment) String() string {
	b, _ := json.MarshalIndent(d, "", "\t")
	return string(b)
}

func (d *Deployment) checkDependencies() error {
	var errs errlist.List
	for _, bin := range []string{"docker", "kubectl"} {
		if _, err := execLookPath(bin); err != nil {
			errs.Add(fmt.Errorf("install dependency %q to deploy", bin))
		}
	}
	return errs.Err()
}

type kubeVersion struct {
	ClientVersion    *kversion.Info `json:"clientVersion,omitempty" yaml:"clientVersion,omitempty"`
	KustomizeVersion string         `json:"kustomizeVersion,omitempty" yaml:"kustomizeVersion,omitempty"`
	ServerVersion    *kversion.Info `json:"serverVersion,omitempty" yaml:"serverVersion,omitempty"`
}

// event turns the deployment into a cluster event protobuf.
func (d *Deployment) event() *epb.Cluster {
	c := &epb.Cluster{}
	switch d.Cluster.(type) {
	case *ExternalSpec:
		c.Cluster = epb.Cluster_CLUSTER_TYPE_EXTERNAL
	case *KindSpec:
		c.Cluster = epb.Cluster_CLUSTER_TYPE_KIND
	case *KubeadmSpec:
		c.Cluster = epb.Cluster_CLUSTER_TYPE_KUBEADM
	}
	switch d.Ingress.(type) {
	case *MetalLBSpec:
		c.Ingress = epb.Cluster_INGRESS_TYPE_METALLB
	}
	switch d.CNI.(type) {
	case *MeshnetSpec:
		c.Cni = epb.Cluster_CNI_TYPE_MESHNET
	}
	for _, cntrl := range d.Controllers {
		switch cntrl.(type) {
		case *CEOSLabSpec:
			c.Controllers = append(c.Controllers, epb.Cluster_CONTROLLER_TYPE_CEOSLAB)
		case *IxiaTGSpec:
			c.Controllers = append(c.Controllers, epb.Cluster_CONTROLLER_TYPE_IXIATG)
		case *SRLinuxSpec:
			c.Controllers = append(c.Controllers, epb.Cluster_CONTROLLER_TYPE_SRLINUX)
		case *LemmingSpec:
			c.Controllers = append(c.Controllers, epb.Cluster_CONTROLLER_TYPE_LEMMING)
		case *CdnosSpec:
			c.Controllers = append(c.Controllers, epb.Cluster_CONTROLLER_TYPE_CDNOS)
		}
	}
	return c
}

func (d *Deployment) reportDeployEvent(ctx context.Context) func(error) {
	r, err := metrics.NewReporter(ctx, d.ReportUsageProjectID, d.ReportUsageTopicID)
	if err != nil {
		log.Warningf("Unable to create metrics reporter: %v", err)
		return func(_ error) {}
	}
	id, err := r.ReportDeployClusterStart(ctx, d.event())
	if err != nil {
		log.Warningf("Unable to report cluster deployment start event: %v", err)
		return func(_ error) { r.Close() }
	}
	return func(rerr error) {
		defer r.Close()
		if err := r.ReportDeployClusterEnd(ctx, id, rerr); err != nil {
			log.Warningf("Unable to report cluster deployment end event: %v", err)
		}
	}
}

func (d *Deployment) Deploy(ctx context.Context, kubecfg string) (rerr error) {
	if d.ReportUsage {
		finish := d.reportDeployEvent(ctx)
		defer func() { finish(rerr) }()
	}
	if err := d.checkDependencies(); err != nil {
		return fmt.Errorf("failed to check for dependencies: %w", err)
	}
	log.Infof("Deploying cluster...")
	if err := d.Cluster.Deploy(ctx); err != nil {
		return fmt.Errorf("failed to deploy cluster: %w", err)
	}
	log.Infof("Cluster deployed")
	if err := d.Cluster.Healthy(); err != nil {
		return fmt.Errorf("failed to check if cluster is healthy: %w", err)
	}
	log.Infof("Cluster healthy")
	// Once cluster is up, set kClient
	rCfg, err := clientcmd.BuildConfigFromFlags("", kubecfg)
	if err != nil {
		return fmt.Errorf("failed to create k8s config: %w", err)
	}
	if rCfg.QPS < 100 {
		rCfg.QPS = 100
	}
	if rCfg.Burst < 200 {
		rCfg.Burst = 200
	}
	kClient, err := kubernetes.NewForConfig(rCfg)
	if err != nil {
		return fmt.Errorf("failed to create k8s client: %w", err)
	}

	log.Infof("Validating kubectl version")
	if err := validateKubectlVersion(); err != nil {
		return fmt.Errorf("kubectl version outside of supported range: %v", err)
	}

	log.Infof("Validating cluster server version")
	if err := d.validateClusterVersion(kClient); err != nil {
		return fmt.Errorf("cluster server version validation failed: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)

	// Watch the container status of the pods so we can fail if a container fails to start running.
	if w, err := pods.NewWatcher(ctx, kClient, "", cancel); err != nil {
		log.Warningf("Failed to start pod watcher: %v", err)
	} else {
		w.SetProgress(d.Progress)
		defer func() {
			cancel()
			rerr = w.Cleanup(rerr)
		}()
	}
	// Watch for incoming events to fail early in case of events signaling unrecoverable errors.
	if w, err := events.NewWatcher(ctx, kClient, "", cancel); err != nil {
		log.Warningf("Failed to start event watcher: %v", err)
	} else {
		w.SetProgress(d.Progress)
		defer func() {
			cancel()
			rerr = w.Cleanup(rerr)
		}()
	}

	// Inject the clients into every component up front.  Ingress needs its
	// client during Deploy, and the others only happen to get away without
	// one because their Deploy is a plain kubectl apply today.
	d.Ingress.SetKClient(kClient)
	d.Ingress.SetRCfg(rCfg)
	d.Ingress.SetDockerNetworkResourceName(d.Cluster.GetDockerNetworkResourceName())
	d.CNI.SetKClient(kClient)
	for _, c := range d.Controllers {
		c.SetKClient(kClient)
	}

	if err := d.deployComponents(ctx); err != nil {
		return err
	}
	log.Infof("Ingress, CNI and controllers deployed and healthy")
	return nil
}

// deployComponents brings up the ingress, CNI and controllers.
//
// They are independent of each other: each applies its own manifests and then
// waits for its own workloads in its own namespace.  Deploying them
// concurrently makes a deployment cost the slowest component rather than the
// sum of all of them.
func (d *Deployment) deployComponents(ctx context.Context) error {
	dCtx, dCancel := context.WithTimeout(ctx, d.timeout())
	defer dCancel()
	g, gCtx := errgroup.WithContext(dCtx)

	start := func(name string, c component) {
		// A component that was never configured has nothing to deploy.  The
		// sequential code often never reached a nil component because an
		// earlier one failed first; running them together always reaches it,
		// so say so rather than panicking.
		if c == nil {
			log.Warningf("No %s configured, skipping", name)
			return
		}
		g.Go(func() error {
			// Tag any command this component runs, so its output can be
			// picked out of the interleaved log.
			cCtx := run.WithLabel(gCtx, name)
			log.Infof("Deploying %s...", name)
			if err := c.Deploy(cCtx); err != nil {
				return componentErr(name, dCtx, gCtx, nil, fmt.Errorf("failed to deploy %s: %w", name, err))
			}
			log.Infof("%s deployed", name)

			// Each component gets its own health budget, started when that
			// component finished deploying.  A single shared deadline would
			// charge a component for a slow sibling, and would expire for
			// everything still pending at once, hiding which component was
			// actually stuck.
			hCtx, hCancel := context.WithTimeout(gCtx, healthTimeout)
			defer hCancel()
			if err := c.Healthy(hCtx); err != nil {
				return componentErr(name, dCtx, gCtx, hCtx, fmt.Errorf("failed to check if %s is healthy: %w", name, err))
			}
			log.Infof("%s healthy", name)
			return nil
		})
	}

	start("ingress", d.Ingress)
	start("CNI", d.CNI)
	for _, c := range d.Controllers {
		start(controllerName(c), c)
	}
	return g.Wait()
}

// timeout returns the budget for the deployment as a whole.
func (d *Deployment) timeout() time.Duration {
	if d.Timeout > 0 {
		return d.Timeout
	}
	return defaultDeployTimeout
}

// controllerName returns a name for c suitable for logs and errors, derived
// from its type: a *CEOSLabSpec becomes "CEOSLab controller".  Controllers are
// otherwise anonymous, and with several of them coming up at once "controller"
// alone does not say which one failed.
func controllerName(c Controller) string {
	n := fmt.Sprintf("%T", c)
	n = n[strings.LastIndex(n, ".")+1:]
	if n = strings.TrimSuffix(n, "Spec"); n == "" {
		return "controller"
	}
	return n + " controller"
}

// componentErr explains why a component stopped early.  The components share a
// context, so the first failure cancels the rest; without this every other
// component would report an indistinguishable "context canceled" and bury the
// one real error.
//
// overall is the deployment-wide context, group the errgroup context, and own
// the component's own health context, which is nil while it is still
// deploying.
func componentErr(name string, overall, group, own context.Context, err error) error {
	switch {
	case errors.Is(overall.Err(), context.DeadlineExceeded):
		// The whole deployment ran out of time, so this component's own
		// budget is not the interesting fact.
		return fmt.Errorf("%s did not finish before the overall deployment timeout expired: %w", name, err)
	case own != nil && errors.Is(own.Err(), context.DeadlineExceeded):
		return fmt.Errorf("%s was not healthy within %v: %w", name, healthTimeout, err)
	case group.Err() != nil:
		// Either a sibling failed or the deployment was canceled, e.g. by the
		// pod watcher seeing a container fail to start.
		return fmt.Errorf("%s abandoned before completing: %w", name, err)
	default:
		return err
	}
}

func validateKubectlVersion() error {
	output, err := run.OutCommand("kubectl", "version", "--output=yaml")
	if err != nil {
		return fmt.Errorf("failed get kubectl version: %w", err)
	}
	log.V(1).Info("Found k8s versions:\n", string(output))
	kubeYAML := kubeVersion{}
	if err := yaml.Unmarshal(output, &kubeYAML); err != nil {
		return fmt.Errorf("failed get kubectl version: %w", err)
	}
	kClientVersion, err := parseVersion(kubeYAML.ClientVersion.GitVersion)
	if err != nil {
		return fmt.Errorf("failed to parse k8s client version: %w", err)
	}
	kServerVersion, err := parseVersion(kubeYAML.ServerVersion.GitVersion)
	if err != nil {
		return fmt.Errorf("failed to parse k8s server version: %w", err)
	}
	origMajor := kClientVersion.Major
	if kClientVersion.Major < 2 {
		kClientVersion.Major = 0
	} else {
		kClientVersion.Major -= 2
	}
	if kServerVersion.LT(kClientVersion) {
		log.Warning("Kube client and server versions are not within expected range.")
	}
	kClientVersion.Major = origMajor + 2
	if kClientVersion.LT(kServerVersion) {
		log.Warning("Kube client and server versions are not within expected range.")
	}
	return nil
}

// parseVersion takes a github semver string and parses it into a comparable struct
// with prereleases and builds stripped.
func parseVersion(s string) (semver.Version, error) {
	if !strings.HasPrefix(s, "v") {
		return semver.Version{}, fmt.Errorf("missing prefix on major version")
	}
	v, err := semver.Parse(s[1:])
	if err != nil {
		return semver.Version{}, err
	}
	v.Pre = nil
	v.Build = nil
	return v, nil
}

func (d *Deployment) validateClusterVersion(kClient kubernetes.Interface) error {
	info, err := kClient.Discovery().ServerVersion()
	if err != nil {
		return fmt.Errorf("failed to discover cluster server version: %w", err)
	}
	// Allow unconfigured fake discovery clients in unit tests.
	if strings.Contains(info.GitVersion, "Format:%H") {
		log.V(1).Infof("Skipping version validation on fake discovery client: %s", info.GitVersion)
		return nil
	}
	serverVer, err := parseVersion(info.GitVersion)
	if err != nil {
		return fmt.Errorf("failed to parse server version %q: %w", info.GitVersion, err)
	}

	wantVerStr := ""
	switch c := d.Cluster.(type) {
	case *KubeadmSpec:
		wantVerStr = c.KubernetesVersion
		if wantVerStr == "" {
			wantVerStr = defaultKubernetesVersion
		}
	case *KindSpec:
		img := c.Image
		if img == "" {
			img = defaultKindNodeImage
		}
		wantVerStr = extractVersionFromImage(img)
	}

	if wantVerStr != "" {
		wantVer, err := parseVersion(wantVerStr)
		if err != nil {
			return fmt.Errorf("failed to parse expected version %q: %w", wantVerStr, err)
		}
		if serverVer.Major != wantVer.Major || serverVer.Minor != wantVer.Minor {
			return fmt.Errorf("cluster server version mismatch: got %s, want %s", info.GitVersion, wantVerStr)
		}
		log.Infof("Validated cluster server version: %s matches expected %s", info.GitVersion, wantVerStr)
	}
	return nil
}

func extractVersionFromImage(img string) string {
	if idx := strings.Index(img, "@"); idx != -1 {
		img = img[:idx]
	}
	if idx := strings.LastIndex(img, ":"); idx != -1 {
		tag := img[idx+1:]
		if !strings.HasPrefix(tag, "v") && len(tag) > 0 && tag[0] >= '0' && tag[0] <= '9' {
			tag = "v" + tag
		}
		if _, err := parseVersion(tag); err == nil {
			return tag
		}
	}
	return ""
}

func (d *Deployment) Delete() error {
	log.Infof("Deleting cluster...")
	if err := d.Cluster.Delete(); err != nil {
		return fmt.Errorf("failed to delete cluster: %w", err)
	}
	log.Infof("Cluster deleted")
	return nil
}

func (d *Deployment) Healthy(ctx context.Context) error {
	if err := d.Cluster.Healthy(); err != nil {
		return fmt.Errorf("failed to check cluster is healthy: %w", err)
	}
	log.Infof("Cluster healthy")

	// As in Deploy, the components are independent, so check them
	// concurrently and give each its own budget.
	hCtx, hCancel := context.WithTimeout(ctx, d.timeout())
	defer hCancel()
	g, gCtx := errgroup.WithContext(hCtx)

	check := func(name string, c component) {
		if c == nil {
			log.Warningf("No %s configured, skipping health check", name)
			return
		}
		g.Go(func() error {
			cCtx, cancel := context.WithTimeout(gCtx, healthTimeout)
			defer cancel()
			if err := c.Healthy(cCtx); err != nil {
				return componentErr(name, hCtx, gCtx, cCtx, fmt.Errorf("failed to check %s is healthy: %w", name, err))
			}
			log.Infof("%s healthy", name)
			return nil
		})
	}

	check("ingress", d.Ingress)
	check("CNI", d.CNI)
	for _, c := range d.Controllers {
		check(controllerName(c), c)
	}
	return g.Wait()
}

func init() {
	load.Register("External", &load.Spec{
		Type: ExternalSpec{},
		Tag:  "cluster",
	})
}

type ExternalSpec struct {
	Network string `yaml:"network"`
}

func (e *ExternalSpec) Deploy(ctx context.Context) error {
	log.Infof("Deploy is a no-op for the external cluster type")
	return nil
}

func (e *ExternalSpec) Delete() error {
	log.Infof("Delete is a no-op for the external cluster type")
	return nil
}

func (e *ExternalSpec) Healthy() error {
	if err := run.LogCommand("kubectl", "cluster-info"); err != nil {
		return fmt.Errorf("cluster not healthy: %w", err)
	}
	return nil
}

func (e *ExternalSpec) GetName() string {
	return "kne"
}

func (e *ExternalSpec) GetDockerNetworkResourceName() string {
	return e.Network
}

func (e *ExternalSpec) Apply(cfg []byte) error {
	return kubectlApply(cfg)
}

func kubectlApply(cfg []byte) error {
	return run.LogCommandWithInput(cfg, "kubectl", "apply", "-f", "-")
}

func init() {
	load.Register("Kubeadm", &load.Spec{
		Type: KubeadmSpec{},
		Tag:  "cluster",
	})
}

type KubeadmSpec struct {
	CRISocket                   string `yaml:"criSocket"`
	PodNetworkCIDR              string `yaml:"podNetworkCIDR"`
	PodNetworkAddOnManifest     string `yaml:"podNetworkAddOnManifest" kne:"yaml"`
	PodNetworkAddOnManifestData []byte
	CredentialProviderConfig    string `yaml:"credentialProviderConfig" kne:"yaml"`
	TokenTTL                    string `yaml:"tokenTTL"`
	Network                     string `yaml:"network"`
	AllowControlPlaneScheduling bool   `yaml:"allowControlPlaneScheduling"`
	ImageRepository             string `yaml:"imageRepository"`
	ServiceNodePortRange        string `yaml:"serviceNodePortRange"`
	KubernetesVersion           string `yaml:"kubernetesVersion"`
}

func (k *KubeadmSpec) checkDependencies() error {
	var errs errlist.List
	bins := []string{"kubeadm"}
	for _, bin := range bins {
		if _, err := execLookPath(bin); err != nil {
			errs.Add(fmt.Errorf("install dependency %q to deploy", bin))
		}
	}
	return errs.Err()
}

func (k *KubeadmSpec) Deploy(ctx context.Context) error {
	if err := k.checkDependencies(); err != nil {
		return fmt.Errorf("failed to check for dependencies: %w", err)
	}
	imageRepository := defaultKubeadmImageRepository
	if k.ImageRepository != "" {
		imageRepository = k.ImageRepository
	}
	portRange := "10000-32767"
	if k.ServiceNodePortRange != "" {
		portRange = k.ServiceNodePortRange
	}
	k8sVersion := defaultKubernetesVersion
	if k.KubernetesVersion != "" {
		k8sVersion = k.KubernetesVersion
	}
	cfgPath, cleanup, err := kubeadm.CreateInitConfigFile(kubeadm.InitConfigOptions{
		CRISocket:            k.CRISocket,
		PodNetworkCIDR:       k.PodNetworkCIDR,
		TokenTTL:             k.TokenTTL,
		ImageRepository:      imageRepository,
		ServiceNodePortRange: portRange,
		KubernetesVersion:    k8sVersion,
	})
	if err != nil {
		return fmt.Errorf("failed to create kubeadm init config file: %w", err)
	}
	defer cleanup()
	args := []string{"kubeadm", "init", "--config", cfgPath}
	log.Infof("Creating kubeadm cluster with: %v", args)
	if out, err := run.OutLogCommand("sudo", args...); err != nil {
		msg := []string{}
		// Filter output to only show lines relevant to the error message. For kubeadm these are lines
		// containing "error" in any case.
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(strings.ToLower(line), "error") {
				msg = append(msg, line)
			}
		}
		return fmt.Errorf("%w: %v", err, strings.Join(msg, ", "))
	}
	log.Infof("Deployed kubeadm cluster")
	kubeDir := filepath.Join(homeDir(), ".kube")
	if err := os.MkdirAll(kubeDir, 0750); err != nil {
		return err
	}
	b, err := run.OutCommand("sudo", "cat", "/etc/kubernetes/admin.conf")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(kubeDir, "config"), b, 0600); err != nil {
		return err
	}
	if k.AllowControlPlaneScheduling {
		if err := run.LogCommand("kubectl", "taint", "nodes", "--all", "node-role.kubernetes.io/control-plane:NoSchedule-"); err != nil {
			return err
		}
	}
	// If add on is provided, apply it.
	if k.PodNetworkAddOnManifestData != nil {
		f, err := os.CreateTemp("", "kubeadm-pod-network-add-on-manifest-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(k.PodNetworkAddOnManifestData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		k.PodNetworkAddOnManifest = f.Name()
	}
	if k.PodNetworkAddOnManifest != "" {
		b, err := os.ReadFile(k.PodNetworkAddOnManifest)
		if err != nil {
			return err
		}
		if err := kubectlApply(b); err != nil {
			return err
		}
	}
	// If credential provider config provided, apply it.
	if k.CredentialProviderConfig != "" {
		if err := kubeadm.EnableCredentialProvider(k.CredentialProviderConfig); err != nil {
			return err
		}
	}
	// Create a new docker network if not specified.
	if k.Network == "" {
		k.Network = "kne-kubeadm-" + uuid.New()
		if err := run.LogCommand("docker", "network", "create", k.Network); err != nil {
			return err
		}
	}
	return nil
}

func (k *KubeadmSpec) Delete() error {
	args := []string{"kubeadm", "reset", "--force"}
	if k.CRISocket != "" {
		args = append(args, "--cri-socket", k.CRISocket)
	}
	if err := run.LogCommand("sudo", args...); err != nil {
		return err
	}
	return nil
}

func (k *KubeadmSpec) Healthy() error {
	if err := run.LogCommand("kubectl", "cluster-info"); err != nil {
		return fmt.Errorf("cluster not healthy: %w", err)
	}
	return nil
}

func (k *KubeadmSpec) GetName() string {
	return "kne"
}

func (k *KubeadmSpec) GetDockerNetworkResourceName() string {
	return k.Network
}

func (k *KubeadmSpec) Apply(cfg []byte) error {
	return kubectlApply(cfg)
}

func init() {
	load.Register("Kind", &load.Spec{
		Type: KindSpec{},
		Tag:  "cluster",
	})
}

type KindSpec struct {
	Name                     string            `yaml:"name"`
	Recycle                  bool              `yaml:"recycle"`
	Version                  string            `yaml:"version"`
	Image                    string            `yaml:"image"`
	Retain                   bool              `yaml:"retain"`
	Wait                     time.Duration     `yaml:"wait"`
	Kubecfg                  string            `yaml:"kubecfg" kne:"yaml"`
	GoogleArtifactRegistries []string          `yaml:"googleArtifactRegistries"`
	ContainerImages          map[string]string `yaml:"containerImages"`
	KindConfigFile           string            `yaml:"config" kne:"yaml"`
	AdditionalManifests      []string          `yaml:"additionalManifests" kne:"yaml"`
}

func (k *KindSpec) checkDependencies() error {
	var errs errlist.List
	bins := []string{"kind"}
	for _, bin := range bins {
		if _, err := execLookPath(bin); err != nil {
			errs.Add(fmt.Errorf("install dependency %q to deploy", bin))
		}
	}
	if errs.Err() != nil {
		return errs.Err()
	}
	if k.Version != "" {
		wantV, err := parseVersion(k.Version)
		if err != nil {
			return fmt.Errorf("failed to parse desired kind version: %w", err)
		}

		stdout, err := run.OutCommand("kind", "version")
		if err != nil {
			return fmt.Errorf("failed to get kind version: %w", err)
		}

		vKindFields := strings.Fields(string(stdout))
		if len(vKindFields) < 2 {
			return fmt.Errorf("failed to parse kind version from: %s", stdout)
		}

		gotV, err := parseVersion(vKindFields[1])
		if err != nil {
			return fmt.Errorf("kind version check failed: %w", err)
		}
		if gotV.LT(wantV) {
			return fmt.Errorf("kind version check failed: got %s, want %s. install with `go install sigs.k8s.io/kind@v%s`", gotV, wantV, wantV)
		}
		log.Infof("kind version valid: got %s want %s", gotV, wantV)
	}
	return nil
}

func (k *KindSpec) create() error {
	// Create a KNE dir under /tmp intended to hold files to be mounted into the kind cluster.
	if err := node.EnsureConfigDir(kindConfigDir); err != nil {
		return err
	}
	if k.Recycle {
		log.Infof("Attempting to recycle existing cluster %q...", k.Name)
		if err := run.LogCommand("kubectl", "cluster-info", "--context", fmt.Sprintf("kind-%s", k.Name)); err == nil {
			log.Infof("Recycling existing cluster %q", k.Name)
			return nil
		}
	}
	args := []string{"create", "cluster"}
	if k.Name != "" {
		args = append(args, "--name", k.Name)
	}
	if k.Image == "" {
		k.Image = defaultKindNodeImage
	}
	args = append(args, "--image", k.Image)
	if k.Retain {
		args = append(args, "--retain")
	}
	if k.Wait != 0 {
		args = append(args, "--wait", k.Wait.String())
	}
	if k.Kubecfg != "" {
		args = append(args, "--kubeconfig", k.Kubecfg)
	}
	if k.KindConfigFile != "" {
		args = append(args, "--config", k.KindConfigFile)
	}
	log.Infof("Creating kind cluster with: %v", args)
	if out, err := run.OutLogCommand("kind", args...); err != nil {
		msg := []string{}
		// Filter output to only show lines relevant to the error message. For kind these are lines
		// prefixed with "ERROR" or "Command Output".
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "ERROR") || strings.HasPrefix(line, "Command Output") {
				msg = append(msg, line)
			}
		}
		return fmt.Errorf("%w: %v", err, strings.Join(msg, ", "))
	}
	log.Infof("Deployed kind cluster: %s", k.Name)
	return nil
}

func (k *KindSpec) Deploy(ctx context.Context) error {
	if err := k.checkDependencies(); err != nil {
		return fmt.Errorf("failed to check for dependencies: %w", err)
	}

	if err := k.create(); err != nil {
		return fmt.Errorf("failed to create kind cluster: %w", err)
	}

	// If the script is found, then run it. Else silently ignore it.
	// The set_pid_max script modifies the kernel.pid_max value to
	// be acceptable for the Cisco 8000e container.
	if _, err := os.Stat(setPIDMaxScript); err == nil {
		if out, err := run.OutLogCommand(setPIDMaxScript); err != nil {
			if len(out) != 0 {
				return fmt.Errorf("failed to exec set_pid_max script: %w: %s", err, strings.TrimSpace(string(out)))
			}
			return fmt.Errorf("failed to exec set_pid_max script: %w", err)
		}
	}

	for _, s := range k.AdditionalManifests {
		log.Infof("Found manifest %q", s)
		if err := run.LogCommand("kubectl", "apply", "-f", s); err != nil {
			return fmt.Errorf("failed to deploy manifest: %w", err)
		}
	}

	if len(k.GoogleArtifactRegistries) != 0 {
		log.Infof("Setting up GAR access for %v", k.GoogleArtifactRegistries)
		if err := k.setupGoogleArtifactRegistryAccess(ctx); err != nil {
			return fmt.Errorf("failed to setup GAR access: %w", err)
		}
	}

	if len(k.ContainerImages) != 0 {
		log.Infof("Loading container images")
		if err := k.loadContainerImages(); err != nil {
			return fmt.Errorf("failed to load container images: %w", err)
		}
	}

	// If any additional manifests were provided, there is a chance they started new deployment, e.g.,
	// a manifest file might deploy a webhook that needs to be running before proceeding with later
	// stages such as topology creation. Hence, we Wait for any potential deployments to complete.
	// If no deployments were configured, the waiting status call simply returns immediately with a
	// "No resources found in default namespace." error message that we should warn about.
	if len(k.AdditionalManifests) > 0 {
		log.Infof("Waiting for potential manifest-issued deployments to complete")
		if err := run.LogCommand("kubectl", "rollout", "status", "deployment", "-w"); err != nil {
			log.Warningf("Unable to wait for deployments to complete: %v", err)
		}
	}
	return nil
}

func (k *KindSpec) Delete() error {
	args := []string{"delete", "cluster"}
	if k.Name != "" {
		args = append(args, "--name", k.Name)
	}
	if err := run.LogCommand("kind", args...); err != nil {
		return fmt.Errorf("failed to delete cluster: %w", err)
	}
	return nil
}

func (k *KindSpec) Healthy() error {
	if err := run.LogCommand("kubectl", "cluster-info", "--context", fmt.Sprintf("kind-%s", k.GetName())); err != nil {
		return fmt.Errorf("cluster not healthy: %w", err)
	}
	return nil
}

func (k *KindSpec) GetName() string {
	if k.Name != "" {
		return k.Name
	}
	return "kne"
}

func (k *KindSpec) GetDockerNetworkResourceName() string {
	return "kind"
}

func (k *KindSpec) Apply(cfg []byte) error {
	return kubectlApply(cfg)
}

func (k *KindSpec) setupGoogleArtifactRegistryAccess(ctx context.Context) error {
	return kindSetupGARAccess(ctx, k.GoogleArtifactRegistries)
}

func (k *KindSpec) loadContainerImages() error {
	for s, d := range k.ContainerImages {
		if s == "" {
			return fmt.Errorf("source container must not be empty")
		}
		if d == "" {
			log.Infof("Loading %q", s)
			d = s
		} else {
			log.Infof("Loading %q as %q", s, d)
		}
		if err := kindLoadContainerImage(s, d, k.Name); err != nil {
			return err
		}
	}
	log.Infof("Loaded all container images")
	return nil
}

func loadContainerImageWithFallback(src, dst, clusterName string) error {
	// First attempt: try exporting from containerd (k8s.io namespace) if ctr is available and image exists.
	if tryLoadFromContainerd(src, dst, clusterName) {
		return nil
	}

	// Fallback: use docker pull, tag, and kind load docker-image.
	retries := 3
	var out []byte
	var err error
	for ; ; retries-- {
		out, err = run.OutCommand("docker", "pull", src)
		// Command succeeded or out of retries then break.
		if err == nil || retries == 0 {
			break
		}
		// If container is not found or does not exist, the error is considered not retriable.
		if err != nil && (strings.Contains(string(out), "not found") || strings.Contains(string(out), "does not exist")) {
			err = fmt.Errorf("container not found: %w", err)
			break
		}
		log.Warningf("Failed to pull %q: %v (will retry %d times)", src, err, retries)
		time.Sleep(pullRetryDelay)
	}
	if err != nil {
		return err
	}
	if dst != src {
		if err := run.LogCommand("docker", "tag", src, dst); err != nil {
			return fmt.Errorf("failed to tag %q with %q: %w", src, dst, err)
		}
	}
	args := []string{"load", "docker-image", dst}
	if clusterName != "" {
		args = append(args, "--name", clusterName)
	}
	if err := run.LogCommand("kind", args...); err != nil {
		return fmt.Errorf("failed to load %q: %w", dst, err)
	}
	return nil
}

// normalizeImageRef returns the fully-qualified form of ref (e.g.
// "kne/init-wait" becomes "docker.io/kne/init-wait:latest"), which is the form
// the containerd CRI plugin uses for image names.
func normalizeImageRef(ref string) (string, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", err
	}
	return reference.TagNameOnly(named).String(), nil
}

// tryLoadFromContainerd attempts to load src from the host containerd (k8s.io
// namespace) into the kind cluster as dst. It returns false if the caller
// should fall back to loading the image through docker.
//
// The host containerd is treated as read-only: it may also back a kubeadm
// cluster, and adding or removing image names in it leaves the CRI image
// cache with references to names that do not exist, which causes kubelet to
// fail to create containers from that image. Any renaming is done inside the
// kind nodes instead.
func tryLoadFromContainerd(src, dst, clusterName string) bool {
	if _, err := execLookPath("ctr"); err != nil {
		return false
	}
	// Images in the CRI namespace are stored under fully-qualified names, so a
	// src that is not fully-qualified cannot be found there. Importing a
	// non-normalized name into a kind node would also confuse the CRI plugin
	// in that node.
	if n, err := normalizeImageRef(src); err != nil || n != src {
		return false
	}
	dstRef, err := normalizeImageRef(dst)
	if err != nil {
		log.Warningf("Failed to parse image reference %q: %v", dst, err)
		return false
	}
	if err := run.LogCommand("sudo", "ctr", "-n", "k8s.io", "images", "check", fmt.Sprintf("name==%s", src)); err != nil {
		return false
	}
	// Use a private directory and let ctr (running as root) create the archive
	// itself. A file pre-created by this user in a sticky world-writable
	// directory such as /tmp cannot be opened for writing by root when
	// fs.protected_regular is enabled.
	tmpDir, err := os.MkdirTemp("", "kind-load-")
	if err != nil {
		log.Warningf("Failed to create temp dir for image archive: %v", err)
		return false
	}
	defer func() {
		if err := os.RemoveAll(tmpDir); err != nil {
			log.Warningf("Failed to remove temp dir %q: %v", tmpDir, err)
		}
	}()
	archive := filepath.Join(tmpDir, "image.tar")

	if err := run.LogCommand("sudo", "ctr", "-n", "k8s.io", "images", "export", archive, src); err != nil {
		log.Warningf("Failed to export %q from containerd: %v", src, err)
		return false
	}
	args := []string{"load", "image-archive", archive}
	if clusterName != "" {
		args = append(args, "--name", clusterName)
	}
	if err := run.LogCommand("kind", args...); err != nil {
		log.Warningf("Failed to load image archive %q into kind cluster %q: %v", archive, clusterName, err)
		return false
	}
	if dstRef != src {
		if err := retagInKindNodes(src, dstRef, clusterName); err != nil {
			log.Warningf("Failed to tag %q as %q in kind cluster %q: %v", src, dstRef, clusterName, err)
			return false
		}
	}
	log.Infof("Successfully loaded %q as %q from containerd into kind cluster %q", src, dstRef, clusterName)
	return true
}

// retagInKindNodes adds the name dst to the image src in the containerd of
// every node in the kind cluster. dst must be fully-qualified so the CRI
// plugin in each node resolves it to an existing image.
func retagInKindNodes(src, dst, clusterName string) error {
	args := []string{"get", "nodes"}
	if clusterName != "" {
		args = append(args, "--name", clusterName)
	}
	out, err := run.OutCommand("kind", args...)
	if err != nil {
		return fmt.Errorf("failed to list kind nodes: %w: %s", err, strings.TrimSpace(string(out)))
	}
	var nodes []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		// Node names never contain spaces; skip any informational output.
		if line == "" || strings.ContainsAny(line, " \t") {
			continue
		}
		nodes = append(nodes, line)
	}
	if len(nodes) == 0 {
		return fmt.Errorf("no nodes found for kind cluster %q", clusterName)
	}
	for _, n := range nodes {
		if err := run.LogCommand("docker", "exec", n, "ctr", "-n", "k8s.io", "images", "tag", "--force", src, dst); err != nil {
			return fmt.Errorf("failed to tag image on node %q: %w", n, err)
		}
	}
	return nil
}

func init() {
	load.Register("MetalLB", &load.Spec{
		Type: MetalLBSpec{},
		Tag:  "ingress",
	})
}

type MetalLBSpec struct {
	IPCount                   int    `yaml:"ip_count"`
	ManifestDir               string `yaml:"manifests"`
	Manifest                  string `yaml:"manifest" kne:"yaml"`
	ManifestData              []byte
	dockerNetworkResourceName string
	kClient                   kubernetes.Interface
	mClient                   metallbclientv1.Interface
	rCfg                      *rest.Config
	dClient                   dclient.NetworkAPIClient
}

func (m *MetalLBSpec) SetKClient(c kubernetes.Interface) {
	m.kClient = c
}

func (m *MetalLBSpec) SetRCfg(cfg *rest.Config) {
	m.rCfg = cfg
}

func (m *MetalLBSpec) SetDockerNetworkResourceName(name string) {
	m.dockerNetworkResourceName = name
}

func inc(ip net.IP, cnt int) {
	for cnt > 0 {
		for j := len(ip) - 1; j >= 0; j-- {
			ip[j]++
			if ip[j] > 0 {
				break
			}
		}
		cnt--
	}
}

func makePool(n *net.IPNet, count int) *metallbv1.IPAddressPool {
	start := make(net.IP, len(n.IP))
	copy(start, n.IP)
	inc(start, 50)
	end := make(net.IP, len(start))
	copy(end, start)
	inc(end, count)
	return &metallbv1.IPAddressPool{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "metallb-system",
			Name:      "kne-service-pool",
		},
		Spec: metallbv1.IPAddressPoolSpec{
			Addresses: []string{fmt.Sprintf("%s - %s", start, end)},
		},
	}
}

func (m *MetalLBSpec) Deploy(ctx context.Context) error {
	var err error
	if m.dClient == nil {
		m.dClient, err = dclient.NewClientWithOpts(dclient.FromEnv, dclient.WithAPIVersionNegotiation())
		if err != nil {
			return fmt.Errorf("failed to create docker client: %w", err)
		}
	}
	if m.mClient == nil {
		m.mClient, err = metallbclientv1.NewForConfig(m.rCfg)
		if err != nil {
			return fmt.Errorf("failed to create metallb client: %w", err)
		}
	}

	log.Infof("Creating metallb namespace")
	if m.ManifestData != nil {
		f, err := os.CreateTemp("", "metallb-manifest-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(m.ManifestData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		m.Manifest = f.Name()
	}
	if m.Manifest == "" && m.ManifestDir != "" {
		log.Errorf("Deploying MetalLB using the directory 'manifests' field (%v) is deprecated, instead provide the filepath of the manifest file directly using the 'manifest' field going forward", m.ManifestDir)
		m.Manifest = filepath.Join(m.ManifestDir, "metallb-native.yaml")
	}
	log.Infof("Deploying MetalLB from: %s", m.Manifest)
	if err := run.LogCommandContext(ctx, "kubectl", "apply", "-f", m.Manifest); err != nil {
		return fmt.Errorf("failed to deploy metallb: %w", err)
	}
	if _, err := m.kClient.CoreV1().Secrets("metallb-system").Get(ctx, "memberlist", metav1.GetOptions{}); err != nil {
		log.Infof("Creating metallb secret")
		d := make([]byte, 16)
		if _, err := rand.Read(d); err != nil {
			return err
		}
		s := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: "memberlist",
			},
			StringData: map[string]string{
				"secretkey": base64.StdEncoding.EncodeToString(d),
			},
		}
		if _, err := m.kClient.CoreV1().Secrets("metallb-system").Create(ctx, s, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("failed to create metallb secret: %w", err)
		}
	}

	// Wait for metallb to be healthy
	if err := m.Healthy(ctx); err != nil {
		return fmt.Errorf("metallb not healthy: %w", err)
	}

	if _, err = m.mClient.IPAddressPool("metallb-system").Get(ctx, "kne-service-pool", metav1.GetOptions{}); err != nil {
		log.Infof("Applying metallb ingress config")
		// Get Network information from docker.
		nr, err := m.dClient.NetworkList(ctx, dclient.NetworkListOptions{})
		if err != nil {
			return fmt.Errorf("failed to get docker network list: %w", err)
		}
		var netSummary network.Summary
		for _, v := range nr.Items {
			name := m.dockerNetworkResourceName
			if name == "" {
				name = "bridge"
			}
			if v.Name == name {
				netSummary = v
				break
			}
		}
		var n *net.IPNet
		for _, ipRange := range netSummary.IPAM.Config {
			if !ipRange.Subnet.IsValid() {
				continue
			}
			_, ipNet, err := net.ParseCIDR(ipRange.Subnet.String())
			if err != nil {
				return fmt.Errorf("failed to parse cidr: %w", err)
			}
			if ipNet.IP.To4() != nil {
				n = ipNet
				break
			}
		}
		if n == nil {
			return fmt.Errorf("failed to find kind ipv4 docker net")
		}
		pool := makePool(n, m.IPCount)
		retries := 5
		for ; ; retries-- {
			_, err = m.mClient.IPAddressPool("metallb-system").Create(ctx, pool, metav1.CreateOptions{})
			if err == nil || retries == 0 {
				break
			}
			log.Warningf("Failed to create address polling (will retry %d times)", retries)
			time.Sleep(poolRetryDelay)
		}
		if err != nil {
			return err
		}
		l2Advert := &metallbv1.L2Advertisement{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kne-l2-service-pool",
				Namespace: "metallb-system",
			},
			Spec: metallbv1.L2AdvertisementSpec{
				IPAddressPools: []string{"kne-service-pool"},
			},
		}
		if _, err = m.mClient.L2Advertisement("metallb-system").Create(ctx, l2Advert, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("failed to create metallb L2 advertisement: %w", err)
		}
	}
	return nil
}

func (m *MetalLBSpec) Healthy(ctx context.Context) error {
	return deploymentHealthy(ctx, m.kClient, "metallb-system")
}

func init() {
	load.Register("Meshnet", &load.Spec{
		Type: MeshnetSpec{},
		Tag:  "cni",
	})
}

type MeshnetSpec struct {
	ManifestDir  string `yaml:"manifests"`
	Manifest     string `yaml:"manifest" kne:"yaml"`
	ManifestData []byte
	kClient      kubernetes.Interface
}

func (m *MeshnetSpec) SetKClient(c kubernetes.Interface) {
	m.kClient = c
}

func (m *MeshnetSpec) Deploy(ctx context.Context) error {
	if m.ManifestData != nil {
		f, err := os.CreateTemp("", "meshnet-manifest-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(m.ManifestData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		m.Manifest = f.Name()
	}
	if m.Manifest == "" && m.ManifestDir != "" {
		log.Errorf("Deploying Meshnet using the directory 'manifests' field (%v) is deprecated, instead provide the filepath of the manifest file directly using the 'manifest' field going forward", m.ManifestDir)
		m.Manifest = filepath.Join(m.ManifestDir, "manifest.yaml")
	}
	log.Infof("Deploying Meshnet from: %s", m.Manifest)
	if err := run.LogCommandContext(ctx, "kubectl", "apply", "-f", m.Manifest); err != nil {
		return fmt.Errorf("failed to deploy meshnet: %w", err)
	}
	log.Infof("Meshnet Deployed")
	return nil
}

func (m *MeshnetSpec) Healthy(ctx context.Context) error {
	log.Infof("Waiting on Meshnet to be Healthy")
	w, err := m.kClient.AppsV1().DaemonSets("meshnet").Watch(ctx, metav1.ListOptions{
		FieldSelector: fields.SelectorFromSet(fields.Set{metav1.ObjectNameField: "meshnet"}).String(),
	})
	if err != nil {
		return fmt.Errorf("failed to create watcher for meshnet daemonset: %w", err)
	}
	defer w.Stop()
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("context canceled before meshnet healthy: %w", ctx.Err())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("context canceled before meshnet healthy: %w", ctx.Err())
		case e, ok := <-w.ResultChan():
			if !ok {
				return fmt.Errorf("watch channel closed before meshnet healthy")
			}
			if e.Type == watch.Error {
				return fmt.Errorf("watch failed before meshnet healthy: %w", apierrors.FromObject(e.Object))
			}
			d, ok := e.Object.(*appsv1.DaemonSet)
			if !ok {
				return fmt.Errorf("invalid object type: %T", e.Object)
			}
			if d.Status.NumberReady == d.Status.DesiredNumberScheduled &&
				d.Status.NumberUnavailable == 0 {
				log.Infof("Meshnet Healthy")
				return nil
			}
		}
	}
}

func init() {
	load.Register("CEOSLab", &load.Spec{
		Type: CEOSLabSpec{},
		Tag:  "controllers",
	})
}

type CEOSLabSpec struct {
	ManifestDir  string `yaml:"manifests"`
	Operator     string `yaml:"operator" kne:"yaml"`
	OperatorData []byte
	kClient      kubernetes.Interface
}

func (c *CEOSLabSpec) SetKClient(k kubernetes.Interface) {
	c.kClient = k
}

func (c *CEOSLabSpec) Deploy(ctx context.Context) error {
	if c.OperatorData != nil {
		f, err := os.CreateTemp("", "ceoslab-operator-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(c.OperatorData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		c.Operator = f.Name()
	}
	if c.Operator == "" && c.ManifestDir != "" {
		log.Errorf("Deploying CEOSLab controller using the directory 'manifests' field (%v) is deprecated, instead provide the filepath of the operator file directly using the 'operator' field going forward", c.ManifestDir)
		c.Operator = filepath.Join(c.ManifestDir, "manifest.yaml")
	}
	log.Infof("Deploying CEOSLab controller from: %s", c.Operator)
	if err := run.LogCommandContext(ctx, "kubectl", "apply", "-f", c.Operator); err != nil {
		return fmt.Errorf("failed to deploy ceoslab operator: %w", err)
	}
	log.Infof("CEOSLab controller deployed")
	return nil
}

func (c *CEOSLabSpec) Healthy(ctx context.Context) error {
	return deploymentHealthy(ctx, c.kClient, "arista-ceoslab-operator-system")
}

func init() {
	load.Register("Lemming", &load.Spec{
		Type: LemmingSpec{},
		Tag:  "controllers",
	})
}

type LemmingSpec struct {
	ManifestDir  string `yaml:"manifests"`
	Operator     string `yaml:"operator" kne:"yaml"`
	OperatorData []byte
	kClient      kubernetes.Interface
}

func (l *LemmingSpec) SetKClient(k kubernetes.Interface) {
	l.kClient = k
}

func (l *LemmingSpec) Deploy(ctx context.Context) error {
	if l.OperatorData != nil {
		f, err := os.CreateTemp("", "lemming-operator-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(l.OperatorData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		l.Operator = f.Name()
	}
	if l.Operator == "" && l.ManifestDir != "" {
		log.Errorf("Deploying Lemming controller using the directory 'manifests' field (%v) is deprecated, instead provide the filepath of the operator file directly using the 'operator' field going forward", l.ManifestDir)
		l.Operator = filepath.Join(l.ManifestDir, "manifest.yaml")
	}
	log.Infof("Deploying Lemming controller from: %s", l.Operator)
	if err := run.LogCommandContext(ctx, "kubectl", "apply", "-f", l.Operator); err != nil {
		return fmt.Errorf("failed to deploy lemming operator: %w", err)
	}
	log.Infof("Lemming controller deployed")
	return nil
}

func (l *LemmingSpec) Healthy(ctx context.Context) error {
	return deploymentHealthy(ctx, l.kClient, "lemming-operator")
}

func init() {
	load.Register("SRLinux", &load.Spec{
		Type: SRLinuxSpec{},
		Tag:  "controllers",
	})
}

type SRLinuxSpec struct {
	ManifestDir  string `yaml:"manifests"`
	Operator     string `yaml:"operator" kne:"yaml"`
	OperatorData []byte
	kClient      kubernetes.Interface
}

func (s *SRLinuxSpec) SetKClient(k kubernetes.Interface) {
	s.kClient = k
}

func (s *SRLinuxSpec) Deploy(ctx context.Context) error {
	if s.OperatorData != nil {
		f, err := os.CreateTemp("", "srlinux-operator-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(s.OperatorData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		s.Operator = f.Name()
	}
	if s.Operator == "" && s.ManifestDir != "" {
		log.Errorf("Deploying SRLinux controller using the directory 'manifests' field (%v) is deprecated, instead provide the filepath of the operator file directly using the 'operator' field going forward", s.ManifestDir)
		s.Operator = filepath.Join(s.ManifestDir, "manifest.yaml")
	}
	log.Infof("Deploying SRLinux controller from: %s", s.Operator)
	if err := run.LogCommandContext(ctx, "kubectl", "apply", "-f", s.Operator); err != nil {
		return fmt.Errorf("failed to deploy srlinux operator: %w", err)
	}
	log.Infof("SRLinux controller deployed")
	return nil
}

func (s *SRLinuxSpec) Healthy(ctx context.Context) error {
	return deploymentHealthy(ctx, s.kClient, "srlinux-controller")
}

func init() {
	load.Register("IxiaTG", &load.Spec{
		Type: IxiaTGSpec{},
		Tag:  "controllers",
	})
}

type IxiaTGSpec struct {
	ManifestDir   string `yaml:"manifests"`
	Operator      string `yaml:"operator" kne:"yaml"`
	OperatorData  []byte
	ConfigMap     string `yaml:"configMap" kne:"yaml"`
	ConfigMapData []byte
	kClient       kubernetes.Interface
}

func (i *IxiaTGSpec) SetKClient(k kubernetes.Interface) {
	i.kClient = k
}

func (i *IxiaTGSpec) Deploy(ctx context.Context) error {
	if i.OperatorData != nil {
		f, err := os.CreateTemp("", "ixiatg-operator-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(i.OperatorData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		i.Operator = f.Name()
	}
	if i.Operator == "" && i.ManifestDir != "" {
		log.Errorf("Deploying IxiaTG controller using the directory 'manifests' field (%v) is deprecated, instead provide the filepath of the operator file directly using the 'operator' field going forward", i.ManifestDir)
		i.Operator = filepath.Join(i.ManifestDir, "ixiatg-operator.yaml")
	}
	log.Infof("Deploying IxiaTG controller from: %s", i.Operator)
	if err := run.LogCommandContext(ctx, "kubectl", "apply", "-f", i.Operator); err != nil {
		return fmt.Errorf("failed to deploy ixiatg operator: %w", err)
	}

	if i.ConfigMap == "" && i.ManifestDir != "" {
		for _, name := range []string{"ixiatg-configmap.yaml", "ixia-configmap.yaml"} {
			path := filepath.Join(i.ManifestDir, name)
			if _, err := os.Stat(path); err == nil {
				log.Errorf("Deploying IxiaTG configmap using the directory 'manifests' field (%v) is deprecated, instead provide the filepath of the configmap file directly using the 'configMap' field going forward", i.ManifestDir)
				i.ConfigMap = path
				break
			}
		}
	}

	if i.ConfigMap == "" && i.ConfigMapData == nil {
		log.Warningf("IxiaTG controller deployed without configmap, before creating a topology with ixia-c be sure to create a configmap following https://github.com/open-traffic-generator/keng-operator#keng-operator and apply it using 'kubectl apply -f ixiatg-configmap.yaml'")
		return nil
	}
	if i.ConfigMapData != nil {
		f, err := os.CreateTemp("", "ixiatg-configmap-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(i.ConfigMapData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		i.ConfigMap = f.Name()
	}
	log.Infof("Deploying IxiaTG config map from: %s", i.ConfigMap)
	if err := run.LogCommandContext(ctx, "kubectl", "apply", "-f", i.ConfigMap); err != nil {
		return fmt.Errorf("failed to deploy ixiatg config map: %w", err)
	}
	log.Infof("IxiaTG controller deployed")
	return nil
}

func (i *IxiaTGSpec) Healthy(ctx context.Context) error {
	return deploymentHealthy(ctx, i.kClient, "ixiatg-op-system")
}

func init() {
	load.Register("Cdnos", &load.Spec{
		Type: CdnosSpec{},
		Tag:  "controllers",
	})
}

type CdnosSpec struct {
	Operator     string `yaml:"operator" kne:"yaml"`
	OperatorData []byte
	kClient      kubernetes.Interface
}

func (c *CdnosSpec) SetKClient(k kubernetes.Interface) {
	c.kClient = k
}

func (c *CdnosSpec) Deploy(ctx context.Context) error {
	if c.OperatorData != nil {
		f, err := os.CreateTemp("", "cdnos-operator-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(c.OperatorData); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		c.Operator = f.Name()
	}
	log.Infof("Deploying Cdnos controller from: %s", c.Operator)
	if err := run.LogCommandContext(ctx, "kubectl", "apply", "-f", c.Operator); err != nil {
		return fmt.Errorf("failed to deploy cdnos operator: %w", err)
	}
	log.Infof("Cdnos controller deployed")
	return nil
}

func (c *CdnosSpec) Healthy(ctx context.Context) error {
	return deploymentHealthy(ctx, c.kClient, "cdnos-controller-system")
}

func deploymentHealthy(ctx context.Context, c kubernetes.Interface, name string) error {
	log.Infof("Waiting on deployment %q to be healthy", name)
	w, err := c.AppsV1().Deployments(name).Watch(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to create watcher for deployment %q: %w", name, err)
	}
	defer w.Stop()
	ch := w.ResultChan()
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("context canceled before %q healthy: %w", name, ctx.Err())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("context canceled before %q healthy: %w", name, ctx.Err())
		case e, ok := <-ch:
			if !ok {
				return fmt.Errorf("watch channel closed before %q healthy", name)
			}
			if e.Type == watch.Error {
				return fmt.Errorf("watch failed before %q healthy: %w", name, apierrors.FromObject(e.Object))
			}
			d, ok := e.Object.(*appsv1.Deployment)
			if !ok {
				return fmt.Errorf("invalid object type: %T", e.Object)
			}
			var r int32 = 1
			if d.Spec.Replicas != nil {
				r = *d.Spec.Replicas
			}
			if d.Status.AvailableReplicas == r &&
				d.Status.ReadyReplicas == r &&
				d.Status.UnavailableReplicas == 0 &&
				d.Status.Replicas == r &&
				d.Status.UpdatedReplicas == r {
				log.Infof("Deployment %q healthy", name)
				return nil
			}
		}
	}
}
