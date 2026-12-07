package deploy

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/google/go-cmp/cmp"
	"github.com/moby/moby/api/types/network"
	dclient "github.com/moby/moby/client"
	"github.com/openconfig/gnmi/errdiff"
	mfake "github.com/openconfig/kne/api/metallb/clientset/v1beta1/fake"
	"github.com/openconfig/kne/deploy/mocks"
	kexec "github.com/openconfig/kne/exec"
	fexec "github.com/openconfig/kne/exec/fake"
	"github.com/openconfig/kne/exec/run"
	epb "github.com/openconfig/kne/proto/event"
	"github.com/pkg/errors"
	metallbv1 "go.universe.tf/metallb/api/v1beta1"
	"google.golang.org/protobuf/testing/protocmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kversion "k8s.io/apimachinery/pkg/version"
	"k8s.io/apimachinery/pkg/watch"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	fakecorev1 "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	"k8s.io/client-go/rest"
	ktest "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
)

const (
	verbose = true
)

func init() {
	klog.LogToStderr(false)
}

func TestKubeadmSpec(t *testing.T) {
	ctx := context.Background()

	origHomeDir := homeDir
	defer func() {
		homeDir = origHomeDir
	}()
	homeDir = func() string { return t.TempDir() }

	tests := []struct {
		desc        string
		k           *KubeadmSpec
		resp        []fexec.Response
		execPathErr bool
		wantErr     string
	}{{
		desc:        "kubeadm not found",
		k:           &KubeadmSpec{},
		execPathErr: true,
		wantErr:     `install dependency "kubeadm" to deploy`,
	}, {
		desc: "create cluster",
		k:    &KubeadmSpec{},
		resp: []fexec.Response{
			{Cmd: "sudo", Args: []string{"kubeadm", "init", "--config", ".*"}},
			{Cmd: "sudo", Args: []string{"cat", "/etc/kubernetes/admin.conf"}},
			{Cmd: "docker", Args: []string{"network", "create", "kne-kubeadm-.*"}},
		},
	}, {
		desc: "use containerd",
		k: &KubeadmSpec{
			CRISocket: "unix:///var/run/containerd/containerd.sock",
		},
		resp: []fexec.Response{
			{Cmd: "sudo", Args: []string{"kubeadm", "init", "--config", ".*"}},
			{Cmd: "sudo", Args: []string{"cat", "/etc/kubernetes/admin.conf"}},
			{Cmd: "docker", Args: []string{"network", "create", "kne-kubeadm-.*"}},
		},
	}, {
		desc: "custom image repository",
		k: &KubeadmSpec{
			ImageRepository: "registry.k8s.io",
		},
		resp: []fexec.Response{
			{Cmd: "sudo", Args: []string{"kubeadm", "init", "--config", ".*"}},
			{Cmd: "sudo", Args: []string{"cat", "/etc/kubernetes/admin.conf"}},
			{Cmd: "docker", Args: []string{"network", "create", "kne-kubeadm-.*"}},
		},
	}, {
		desc: "allow control plane scheduling",
		k: &KubeadmSpec{
			AllowControlPlaneScheduling: true,
		},
		resp: []fexec.Response{
			{Cmd: "sudo", Args: []string{"kubeadm", "init", "--config", ".*"}},
			{Cmd: "sudo", Args: []string{"cat", "/etc/kubernetes/admin.conf"}},
			{Cmd: "kubectl", Args: []string{"taint", "nodes", "--all", "node-role.kubernetes.io/control-plane:NoSchedule-"}},
			{Cmd: "docker", Args: []string{"network", "create", "kne-kubeadm-.*"}},
		},
	}, {
		desc: "pod manifest add on data",
		k: &KubeadmSpec{
			PodNetworkAddOnManifestData: []byte("manifest yaml"),
		},
		resp: []fexec.Response{
			{Cmd: "sudo", Args: []string{"kubeadm", "init", "--config", ".*"}},
			{Cmd: "sudo", Args: []string{"cat", "/etc/kubernetes/admin.conf"}},
			{Cmd: "kubectl", Args: []string{"apply", "-f", "-"}},
			{Cmd: "docker", Args: []string{"network", "create", "kne-kubeadm-.*"}},
		},
	}, {
		desc: "provided network",
		k: &KubeadmSpec{
			Network: "my-network",
		},
		resp: []fexec.Response{
			{Cmd: "sudo", Args: []string{"kubeadm", "init", "--config", ".*"}},
			{Cmd: "sudo", Args: []string{"cat", "/etc/kubernetes/admin.conf"}},
		},
	}, {
		desc: "custom service node port range",
		k: &KubeadmSpec{
			ServiceNodePortRange: "20000-30000",
		},
		resp: []fexec.Response{
			{Cmd: "sudo", Args: []string{"kubeadm", "init", "--config", ".*"}},
			{Cmd: "sudo", Args: []string{"cat", "/etc/kubernetes/admin.conf"}},
			{Cmd: "docker", Args: []string{"network", "create", "kne-kubeadm-.*"}},
		},
	}, {
		desc: "custom kubernetes version",
		k: &KubeadmSpec{
			KubernetesVersion: "v1.36.1",
		},
		resp: []fexec.Response{
			{Cmd: "sudo", Args: []string{"kubeadm", "init", "--config", ".*"}},
			{Cmd: "sudo", Args: []string{"cat", "/etc/kubernetes/admin.conf"}},
			{Cmd: "docker", Args: []string{"network", "create", "kne-kubeadm-.*"}},
		},
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			execLookPath = func(_ string) (string, error) {
				if tt.execPathErr {
					return "", errors.New("unable to find on path")
				}
				return "fakePath", nil
			}

			err := tt.k.Deploy(ctx)
			if s := errdiff.Substring(err, tt.wantErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func TestKubectlApply(t *testing.T) {
	tests := []struct {
		desc    string
		cfg     string
		resp    []fexec.Response
		wantErr string
	}{{
		desc: "success",
		cfg:  "valid kubeyaml",
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", "-"}},
		},
	}, {
		desc: "failed to apply",
		cfg:  "invalid",
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", "-"}, Err: "invalid yaml"},
		},
		wantErr: "invalid yaml",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			err := kubectlApply([]byte(tt.cfg))
			if s := errdiff.Substring(err, tt.wantErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func TestKindSpec(t *testing.T) {
	origKindConfigDir := kindConfigDir
	defer func() { kindConfigDir = origKindConfigDir }()
	kindConfigDir = filepath.Join(t.TempDir(), "kne")

	ctx := context.Background()

	origSetPIDMaxScript := setPIDMaxScript
	defer func() {
		setPIDMaxScript = origSetPIDMaxScript
	}()
	setPIDMaxScript = "echo Executing fake set_pid_max script..."

	origPullRetryDelay := pullRetryDelay
	defer func() {
		pullRetryDelay = origPullRetryDelay
	}()
	pullRetryDelay = time.Millisecond

	tests := []struct {
		desc        string
		k           *KindSpec
		resp        []fexec.Response
		execPathErr bool
		setupGARErr bool
		hasCtr      bool
		wantErr     string
	}{{
		desc: "create cluster with cli",
		k: &KindSpec{
			Name: "test",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
	}, {
		desc: "create cluster with recycle",
		k: &KindSpec{
			Name:    "test",
			Recycle: true,
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"cluster-info", "--context", "kind-test"}, Err: "already exists"},
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
	}, {
		desc: "exists cluster with recycle",
		k: &KindSpec{
			Name:    "test",
			Recycle: true,
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"cluster-info", "--context", "kind-test"}},
		},
	}, {
		desc: "unable to find kind cli",
		k: &KindSpec{
			Name: "test",
		},
		execPathErr: true,
		wantErr:     `install dependency "kind" to deploy`,
	}, {
		desc: "create cluster fail",
		k: &KindSpec{
			Name: "test",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}, Err: "failed to create cluster"},
		},
		wantErr: "failed to create cluster",
	}, {
		desc: "create cluster with GAR",
		k: &KindSpec{
			Name:                     "test",
			GoogleArtifactRegistries: []string{"us-west1-docker.pkg.dev", "us-central1-docker.pkg.dev"},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
	}, {
		desc: "create cluster with GAR - failure",
		k: &KindSpec{
			Name:                     "test",
			GoogleArtifactRegistries: []string{"us-west1-docker.pkg.dev", "us-central1-docker.pkg.dev"},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
		setupGARErr: true,
		wantErr:     "failed to setup GAR access",
	}, {
		desc: "create cluster load containers",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "local",
				"gar":    "docker",
			},
			Image:          "foo:latest",
			Retain:         true,
			Wait:           180,
			Kubecfg:        "kubecfg.yaml",
			KindConfigFile: "test.yaml",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", "foo:latest", "--retain", "--wait", "180ns", "--kubeconfig", "kubecfg.yaml", "--config", "test.yaml"}},

			{Cmd: "docker", Args: []string{"pull", "docker"}, OutOfOrder: true},
			{Cmd: "docker", Args: []string{"tag", "docker", "local"}, OutOfOrder: true},
			{Cmd: "kind", Args: []string{"load", "docker-image", "local", "--name", "test"}, OutOfOrder: true},

			{Cmd: "docker", Args: []string{"pull", "gar"}, OutOfOrder: true},
			{Cmd: "docker", Args: []string{"tag", "gar", "docker"}, OutOfOrder: true},
			{Cmd: "kind", Args: []string{"load", "docker-image", "docker", "--name", "test"}, OutOfOrder: true},
		},
	}, {
		desc: "create cluster load containers additional manifests",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "local",
				"gar":    "docker",
			},
			Image:          "foo:latest",
			Retain:         true,
			Wait:           180,
			Kubecfg:        "kubecfg.yaml",
			KindConfigFile: "test.yaml",
			AdditionalManifests: []string{
				"bar:latest",
				"baz:latest",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", "foo:latest", "--retain", "--wait", "180ns", "--kubeconfig", "kubecfg.yaml", "--config", "test.yaml"}},
			{Cmd: "kubectl", Args: []string{"apply", "-f", "bar:latest"}},
			{Cmd: "kubectl", Args: []string{"apply", "-f", "baz:latest"}},
			{Cmd: "kind", Args: []string{"load", "docker-image", "local", "--name", "test"}, OutOfOrder: true},
			{Cmd: "kind", Args: []string{"load", "docker-image", "docker", "--name", "test"}, OutOfOrder: true},
			{Cmd: "docker", Args: []string{"pull", "docker"}, OutOfOrder: true},
			{Cmd: "docker", Args: []string{"tag", "docker", "local"}, OutOfOrder: true},
			{Cmd: "docker", Args: []string{"pull", "gar"}, OutOfOrder: true},
			{Cmd: "docker", Args: []string{"tag", "gar", "docker"}, OutOfOrder: true},
			{Cmd: "kubectl", Args: []string{"rollout", "status", "deployment", "-w"}},
		},
	}, {
		desc: "failed create cluster load containers additional manifests",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "local",
				"gar":    "docker",
			},
			Image:          "foo:latest",
			Retain:         true,
			Wait:           180,
			Kubecfg:        "kubecfg.yaml",
			KindConfigFile: "test.yaml",
			AdditionalManifests: []string{
				"bar:latest",
				"baz:latest",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", "foo:latest", "--retain", "--wait", "180ns", "--kubeconfig", "kubecfg.yaml", "--config", "test.yaml"}},
			{Cmd: "kubectl", Args: []string{"apply", "-f", "bar:latest"}},
			{Cmd: "kubectl", Args: []string{"apply", "-f", "baz:latest"}, Err: "failed to deploy manifest"},
		},
		wantErr: "failed to deploy manifest",
	}, {
		desc: "create cluster load containers - failed all pull attempts",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "local",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "docker", Args: []string{"pull", "docker"}, Err: "failed to pull"},
			{Cmd: "docker", Args: []string{"pull", "docker"}, Err: "failed to pull"},
			{Cmd: "docker", Args: []string{"pull", "docker"}, Err: "failed to pull"},
			{Cmd: "docker", Args: []string{"pull", "docker"}, Err: "failed to pull"},
		},
		wantErr: "failed to pull",
	}, {
		desc: "create cluster load containers - failed initial pull",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "local",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "docker", Args: []string{"pull", "docker"}, Err: "failed to pull"},
			{Cmd: "docker", Args: []string{"pull", "docker"}},
			{Cmd: "docker", Args: []string{"tag", "docker", "local"}},
			{Cmd: "kind", Args: []string{"load", "docker-image", "local", "--name", "test"}},
		},
	}, {
		desc: "create cluster load containers - failed pull container not found",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "local",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "docker", Args: []string{"pull", "docker"}, Err: "failed to pull", Stdout: "not found"},
		},
		wantErr: "not found",
	}, {
		desc: "create cluster load containers - failed tag",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "local",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "docker", Args: []string{"pull", "docker"}},
			{Cmd: "docker", Args: []string{"tag", "docker", "local"}, Err: "failed to tag"},
		},
		wantErr: "failed to tag",
	}, {
		desc: "create cluster load containers - failed load",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "local",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "docker", Args: []string{"pull", "docker"}},
			{Cmd: "docker", Args: []string{"tag", "docker", "local"}},
			{Cmd: "kind", Args: []string{"load", "docker-image", "local", "--name", "test"}, Err: "failed to load"},
		},
		wantErr: "failed to load",
	}, {
		desc: "create cluster load containers - failed empty key",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"": "local",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
		wantErr: "source container must not be empty",
	}, {
		desc: "create cluster load containers - success empty value",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker": "",
			},
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "docker", Args: []string{"pull", "docker"}},
			{Cmd: "kind", Args: []string{"load", "docker-image", "docker", "--name", "test"}},
		},
	}, {
		desc: "create cluster load containers from containerd archive",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"example.com/cached-image:ga": "example.com/cached-image:ga",
			},
		},
		hasCtr: true,
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "check", "name==example.com/cached-image:ga"}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "export", ".*/image.tar", "example.com/cached-image:ga"}},
			{Cmd: "kind", Args: []string{"load", "image-archive", ".*/image.tar", "--name", "test"}},
		},
	}, {
		desc: "create cluster load containers from containerd archive with retag in kind nodes",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"example.com/cached-image:ga": "custom/tag",
			},
		},
		hasCtr: true,
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "check", "name==example.com/cached-image:ga"}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "export", ".*/image.tar", "example.com/cached-image:ga"}},
			{Cmd: "kind", Args: []string{"load", "image-archive", ".*/image.tar", "--name", "test"}},
			{Cmd: "kind", Args: []string{"get", "nodes", "--name", "test"}, Stdout: "test-control-plane\ntest-worker\n"},
			{Cmd: "docker", Args: []string{"exec", "test-control-plane", "ctr", "-n", "k8s.io", "images", "tag", "--force", "example.com/cached-image:ga", "docker.io/custom/tag:latest"}},
			{Cmd: "docker", Args: []string{"exec", "test-worker", "ctr", "-n", "k8s.io", "images", "tag", "--force", "example.com/cached-image:ga", "docker.io/custom/tag:latest"}},
		},
	}, {
		desc: "create cluster load containers from containerd archive dst normalizes to src",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"docker.io/library/cached-image:latest": "cached-image",
			},
		},
		hasCtr: true,
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "check", "name==docker.io/library/cached-image:latest"}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "export", ".*/image.tar", "docker.io/library/cached-image:latest"}},
			{Cmd: "kind", Args: []string{"load", "image-archive", ".*/image.tar", "--name", "test"}},
		},
	}, {
		desc: "create cluster containerd retag in kind node fails falls back to docker",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"example.com/cached-image:ga": "custom/tag",
			},
		},
		hasCtr: true,
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "check", "name==example.com/cached-image:ga"}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "export", ".*/image.tar", "example.com/cached-image:ga"}},
			{Cmd: "kind", Args: []string{"load", "image-archive", ".*/image.tar", "--name", "test"}},
			{Cmd: "kind", Args: []string{"get", "nodes", "--name", "test"}, Stdout: "test-control-plane\n"},
			{Cmd: "docker", Args: []string{"exec", "test-control-plane", "ctr", "-n", "k8s.io", "images", "tag", "--force", "example.com/cached-image:ga", "docker.io/custom/tag:latest"}, Err: "tag failed"},
			{Cmd: "docker", Args: []string{"pull", "example.com/cached-image:ga"}},
			{Cmd: "docker", Args: []string{"tag", "example.com/cached-image:ga", "custom/tag"}},
			{Cmd: "kind", Args: []string{"load", "docker-image", "custom/tag", "--name", "test"}},
		},
	}, {
		desc: "create cluster containerd export fails falls back to docker",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"example.com/cached-image:ga": "example.com/cached-image:ga",
			},
		},
		hasCtr: true,
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "check", "name==example.com/cached-image:ga"}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "export", ".*/image.tar", "example.com/cached-image:ga"}, Err: "permission denied"},
			{Cmd: "docker", Args: []string{"pull", "example.com/cached-image:ga"}},
			{Cmd: "kind", Args: []string{"load", "docker-image", "example.com/cached-image:ga", "--name", "test"}},
		},
	}, {
		desc: "create cluster containerd skipped for non-normalized source",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"short-image": "short-image",
			},
		},
		hasCtr: true,
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "docker", Args: []string{"pull", "short-image"}},
			{Cmd: "kind", Args: []string{"load", "docker-image", "short-image", "--name", "test"}},
		},
	}, {
		desc: "create cluster containerd image check fails falls back to docker",
		k: &KindSpec{
			Name: "test",
			ContainerImages: map[string]string{
				"example.com/uncached-image:ga": "example.com/uncached-image:ga",
			},
		},
		hasCtr: true,
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
			{Cmd: "sudo", Args: []string{"ctr", "-n", "k8s.io", "images", "check", "name==example.com/uncached-image:ga"}, Err: errors.New("image not found")},
			{Cmd: "docker", Args: []string{"pull", "example.com/uncached-image:ga"}},
			{Cmd: "kind", Args: []string{"load", "docker-image", "example.com/uncached-image:ga", "--name", "test"}},
		},
	}, {
		desc: "failed kind version - no prefix",
		k: &KindSpec{
			Name:    "test",
			Version: "0.1.15",
		},
		wantErr: "missing prefix on major version",
	}, {
		desc: "failed kind version - invalid format",
		k: &KindSpec{
			Name:    "test",
			Version: "versionfoo",
		},
		wantErr: "No Major.Minor.Patch elements found",
	}, {
		desc: "failed kind version - invalid major",
		k: &KindSpec{
			Name:    "test",
			Version: "vr.1.1",
		},
		wantErr: `Invalid character(s) found in major number "r"`,
	}, {
		desc: "failed kind version - invalid minor",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.foo.15",
		},
		wantErr: `Invalid character(s) found in minor number "foo"`,
	}, {
		desc: "failed kind version - invalid patch",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.1.foo",
		},
		wantErr: `Invalid character(s) found in patch number "foo"`,
	}, {
		desc: "failed kind version less check",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.15.0",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"version"}, Stdout: "kind v0.14.0 go1.18.2 linux/amd64", Err: "kind version check failed: got v0.14.0, want v0.15.0"},
		},
		wantErr: "kind version check failed: got v0.14.0, want v0.15.0",
	}, {
		desc: "failed kind version exec fail",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.15.0",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"version"}, Err: "failed to get kind version: exec error"},
		},
		wantErr: "failed to get kind version: exec error",
	}, {
		desc: "failed kind version parse",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.15.0",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"version"}, Stdout: "kind "},
		},
		wantErr: "failed to parse kind version from",
	}, {
		desc: "failed kind version got fail parse",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.15.0",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"version"}, Stdout: "kind 0.14.0 go1.18.2 linux/amd64"},
		},
		wantErr: "kind version check failed: missing prefix on major version",
	}, {
		desc: "kind version pass",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.15.0",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"version"}, Stdout: "kind v0.15.0 go1.18.2 linux/amd64"},
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
	}, {
		desc: "kind prerelease version pass",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.15.0",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"version"}, Stdout: "kind v0.15.0-prelease go1.18.2 linux/amd64"},
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
	}, {
		desc: "kind version pass - major",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.15.0",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"version"}, Stdout: "kind v1.15.0 go1.18.2 linux/amd64"},
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
	}, {
		desc: "kind version pass - patch",
		k: &KindSpec{
			Name:    "test",
			Version: "v0.15.0",
		},
		resp: []fexec.Response{
			{Cmd: "kind", Args: []string{"version"}, Stdout: "kind v0.15.1 go1.18.2 linux/amd64"},
			{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		},
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			execLookPath = func(bin string) (string, error) {
				if tt.execPathErr {
					return "", errors.New("unable to find on path")
				}
				if bin == "ctr" && !tt.hasCtr {
					return "", errors.New("ctr not found")
				}
				return "fakePath", nil
			}
			kindSetupGARAccess = func(_ context.Context, _ []string) error {
				if tt.setupGARErr {
					return errors.New("unable to setup GAR access")
				}
				return nil
			}
			err := tt.k.Deploy(ctx)
			if s := errdiff.Substring(err, tt.wantErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

type fakeWatch struct {
	e    []watch.Event
	ch   chan watch.Event
	done chan struct{}
}

func newFakeWatch(e []watch.Event) *fakeWatch {
	f := &fakeWatch{
		e:    e,
		ch:   make(chan watch.Event, 1),
		done: make(chan struct{}),
	}
	go func() {
		for len(f.e) != 0 {
			e := f.e[0]
			f.e = f.e[1:]
			select {
			case f.ch <- e:
			case <-f.done:
				return
			}
		}
	}()
	return f
}
func (f *fakeWatch) Stop() {
	close(f.done)
}

func (f *fakeWatch) ResultChan() <-chan watch.Event {
	return f.ch
}

// TestHealthyWatchFailures covers the health checks that watch a deployment or the meshnet
// daemonset: a failure must be reported with its real cause, and the watch must be stopped.
func TestHealthyWatchFailures(t *testing.T) {
	watchErr := errors.New("connection refused")
	expired := &metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    410,
		Reason:  metav1.StatusReasonExpired,
		Message: "too old resource version: 1 (2)",
	}
	tests := []struct {
		desc        string
		resource    string // "deployments" checks deploymentHealthy, "daemonsets" checks MeshnetSpec.Healthy
		watchErr    error
		events      []watch.Event
		wantErr     string
		wantExpired bool // the returned error must still be recognized as a 410 Expired API error
	}{{
		desc:     "deployment watch cannot be created",
		resource: "deployments",
		watchErr: watchErr,
		wantErr:  `failed to create watcher for deployment "test-ns": connection refused`,
	}, {
		desc:        "deployment watch error event",
		resource:    "deployments",
		events:      []watch.Event{{Type: watch.Error, Object: expired}},
		wantErr:     "too old resource version",
		wantExpired: true,
	}, {
		desc:     "deployment unexpected object",
		resource: "deployments",
		events:   []watch.Event{{Type: watch.Added, Object: &appsv1.DaemonSet{}}},
		wantErr:  "invalid object type: *v1.DaemonSet",
	}, {
		desc:     "meshnet watch cannot be created",
		resource: "daemonsets",
		watchErr: watchErr,
		wantErr:  "failed to create watcher for meshnet daemonset: connection refused",
	}, {
		desc:        "meshnet watch error event",
		resource:    "daemonsets",
		events:      []watch.Event{{Type: watch.Error, Object: expired}},
		wantErr:     "too old resource version",
		wantExpired: true,
	}, {
		desc:     "meshnet unexpected object",
		resource: "daemonsets",
		events:   []watch.Event{{Type: watch.Added, Object: &appsv1.Deployment{}}},
		wantErr:  "invalid object type: *v1.Deployment",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ki := fake.NewSimpleClientset()
			var fw *fakeWatch
			ki.PrependWatchReactor(tt.resource, func(ktest.Action) (bool, watch.Interface, error) {
				if tt.watchErr != nil {
					return true, nil, tt.watchErr
				}
				fw = newFakeWatch(tt.events)
				return true, fw, nil
			})

			var err error
			if tt.resource == "deployments" {
				err = deploymentHealthy(ctx, ki, "test-ns")
			} else {
				m := &MeshnetSpec{}
				m.SetKClient(ki)
				err = m.Healthy(ctx)
			}
			if s := errdiff.Substring(err, tt.wantErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if tt.watchErr != nil && !errors.Is(err, tt.watchErr) {
				t.Errorf("error %v does not wrap %v", err, tt.watchErr)
			}
			if got := apierrors.IsResourceExpired(err); got != tt.wantExpired {
				t.Errorf("apierrors.IsResourceExpired(%v) = %v, want %v", err, got, tt.wantExpired)
			}
			if fw != nil {
				select {
				case <-fw.done:
				default:
					t.Errorf("watch was not stopped")
				}
			}
		})
	}
}

//go:generate go run github.com/golang/mock/mockgen@v1.6.0 -destination=mocks/mock_dnetwork.go -package=mocks github.com/moby/moby/client NetworkAPIClient

func TestMetalLBSpec(t *testing.T) {
	nl := []network.Summary{
		{
			Network: network.Network{
				Name: "kind",
				IPAM: network.IPAM{
					Config: []network.IPAMConfig{
						{
							Subnet: netip.MustParsePrefix("172.18.0.0/16"),
						},
						{
							Subnet: netip.MustParsePrefix("127::0/64"),
						},
					},
				},
			},
		},
		{
			Network: network.Network{
				Name: "bridge",
				IPAM: network.IPAM{
					Config: []network.IPAMConfig{
						{
							Subnet: netip.MustParsePrefix("192.18.0.0/16"),
						},
						{
							Subnet: netip.MustParsePrefix("129::0/64"),
						},
					},
				},
			},
		},
		{
			Network: network.Network{
				Name: "docker",
				IPAM: network.IPAM{
					Config: []network.IPAMConfig{
						{
							Subnet: netip.MustParsePrefix("1.1.1.1/16"),
						},
					},
				},
			},
		},
	}
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: "metallb-system",
		},
	}

	origPoolRetryDelay := poolRetryDelay
	defer func() {
		poolRetryDelay = origPoolRetryDelay
	}()
	poolRetryDelay = time.Millisecond

	tests := []struct {
		desc        string
		m           *MetalLBSpec
		resp        []fexec.Response
		wantConfig  *metallbv1.IPAddressPool
		dErr        string
		hErr        string
		ctx         context.Context
		mockExpects func(*mocks.MockNetworkAPIClient)
		mockKClient func(*fake.Clientset)
		k8sObjects  []runtime.Object
		mObjects    []runtime.Object
	}{{
		desc: "namespace error",
		m: &MetalLBSpec{
			IPCount: 20,
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "namespace error"},
		},
		dErr: "namespace error",
	}, {
		desc: "secret create",
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		m: &MetalLBSpec{
			IPCount: 20,
		},
		mockKClient: func(k *fake.Clientset) {
			k.CoreV1().(*fakecorev1.FakeCoreV1).PrependReactor("get", "secrets", func(action ktest.Action) (handled bool, ret runtime.Object, err error) {
				return true, nil, fmt.Errorf("get secret error")
			})
			k.CoreV1().(*fakecorev1.FakeCoreV1).PrependReactor("create", "secrets", func(action ktest.Action) (handled bool, ret runtime.Object, err error) {
				return true, nil, fmt.Errorf("create secret error")
			})
		},
		dErr: "secret error",
	}, {
		desc: "metallb error",
		m: &MetalLBSpec{
			IPCount: 20,
		},
		k8sObjects: []runtime.Object{
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "metallb-system",
					Name:      "memberlist",
				},
			},
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "metallb error"},
		},
		dErr: "metallb error",
	}, {
		desc: "canceled ctx",
		m: &MetalLBSpec{
			IPCount: 20,
		},
		k8sObjects: []runtime.Object{
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "metallb-system",
					Name:      "memberlist",
				},
			},
		},
		mockExpects: func(m *mocks.MockNetworkAPIClient) {
			m.EXPECT().NetworkList(gomock.Any(), gomock.Any()).Return(dclient.NetworkListResult{Items: nl}, nil)
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
		ctx: canceledCtx,
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		hErr: "context canceled",
	}, {
		desc: "dclient error",
		m: &MetalLBSpec{
			IPCount: 20,
		},
		mockExpects: func(m *mocks.MockNetworkAPIClient) {
			m.EXPECT().NetworkList(gomock.Any(), gomock.Any()).Return(dclient.NetworkListResult{}, fmt.Errorf("dclient error"))
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		dErr: "dclient error",
	}, {
		desc: "valid deployment",
		m: &MetalLBSpec{
			IPCount: 20,
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		wantConfig: &metallbv1.IPAddressPool{
			TypeMeta: metav1.TypeMeta{
				Kind:       "IPAddressPool",
				APIVersion: "metallb.io/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kne-service-pool",
				Namespace: "metallb-system",
			},
			Spec: metallbv1.IPAddressPoolSpec{
				Addresses: []string{"192.18.0.50 - 192.18.0.70"},
			},
		},
		mockExpects: func(m *mocks.MockNetworkAPIClient) {
			m.EXPECT().NetworkList(gomock.Any(), gomock.Any()).Return(dclient.NetworkListResult{Items: nl}, nil)
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "valid deployment - manifest data instead of file",
		m: &MetalLBSpec{
			ManifestData: []byte("a fake manifest"),
			IPCount:      20,
		},
		wantConfig: &metallbv1.IPAddressPool{
			TypeMeta: metav1.TypeMeta{
				Kind:       "IPAddressPool",
				APIVersion: "metallb.io/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kne-service-pool",
				Namespace: "metallb-system",
			},
			Spec: metallbv1.IPAddressPoolSpec{
				Addresses: []string{"192.18.0.50 - 192.18.0.70"},
			},
		},
		mockExpects: func(m *mocks.MockNetworkAPIClient) {
			m.EXPECT().NetworkList(gomock.Any(), gomock.Any()).Return(dclient.NetworkListResult{Items: nl}, nil)
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ".*.yaml"}},
		},
	}, {
		desc: "valid deployment - kind",
		m: &MetalLBSpec{
			IPCount:                   20,
			dockerNetworkResourceName: "kind",
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		wantConfig: &metallbv1.IPAddressPool{
			TypeMeta: metav1.TypeMeta{
				Kind:       "IPAddressPool",
				APIVersion: "metallb.io/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kne-service-pool",
				Namespace: "metallb-system",
			},
			Spec: metallbv1.IPAddressPoolSpec{
				Addresses: []string{"172.18.0.50 - 172.18.0.70"},
			},
		},
		mockExpects: func(m *mocks.MockNetworkAPIClient) {
			m.EXPECT().NetworkList(gomock.Any(), gomock.Any()).Return(dclient.NetworkListResult{Items: nl}, nil)
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: "metallb-system",
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			tt.k8sObjects = append(tt.k8sObjects, d)
			ki := fake.NewSimpleClientset(tt.k8sObjects...)
			if tt.mockKClient != nil {
				tt.mockKClient(ki)
			}
			mi, err := mfake.NewSimpleClientset(tt.mObjects...)
			if err != nil {
				t.Fatalf("failed to create fake client: %v", err)
			}

			tt.m.SetKClient(ki)
			tt.m.mClient = mi
			if tt.mockExpects != nil {
				m := mocks.NewMockNetworkAPIClient(mockCtrl)
				tt.mockExpects(m)
				tt.m.dClient = m
			}

			err = tt.m.Deploy(context.Background())
			if s := errdiff.Substring(err, tt.dErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if err != nil {
				return
			}
			if tt.ctx == nil {
				tt.ctx = context.Background()
			}
			err = tt.m.Healthy(tt.ctx)
			if s := errdiff.Substring(err, tt.hErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if err != nil {
				return
			}
			config, err := tt.m.mClient.IPAddressPool("metallb-system").Get(context.Background(), "kne-service-pool", metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get config: %v", err)
			}
			if s := cmp.Diff(tt.wantConfig, config); s != "" {
				t.Fatalf("invalid config data: \n%s", s)
			}
			l2Advert, err := tt.m.mClient.L2Advertisement("metallb-system").Get(context.Background(), "kne-l2-service-pool", metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get config: %v", err)
			}
			if s := cmp.Diff(&metallbv1.L2Advertisement{
				TypeMeta: metav1.TypeMeta{
					Kind:       "L2Advertisement",
					APIVersion: "metallb.io/v1beta1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kne-l2-service-pool",
					Namespace: "metallb-system",
				},
				Spec: metallbv1.L2AdvertisementSpec{
					IPAddressPools: []string{"kne-service-pool"},
				},
			}, l2Advert); s != "" {
				t.Fatalf("invalid config data: \n%s", s)
			}
		})
	}
}

func TestMeshnetSpec(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	d := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "meshnet",
			Namespace: "meshnet",
		},
	}
	tests := []struct {
		desc string
		m    *MeshnetSpec
		resp []fexec.Response
		dErr string
		hErr string
		ctx  context.Context
	}{{
		desc: "apply error cluster",
		m:    &MeshnetSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "apply error"},
		},
		dErr: "apply error",
	}, {
		desc: "canceled ctx",
		m:    &MeshnetSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		ctx:  canceledCtx,
		hErr: "context canceled",
	}, {
		desc: "valid deployment",
		m:    &MeshnetSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
	}, {
		desc: "valid deployment - manifest data over file",
		m: &MeshnetSpec{
			ManifestData: []byte("fake manifest data"),
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ".*.yaml"}},
		},
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}

			ki := fake.NewSimpleClientset(d)
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.DaemonSet{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "meshnet",
							Namespace: "meshnet",
						},
						Status: appsv1.DaemonSetStatus{
							NumberReady:            0,
							DesiredNumberScheduled: 1,
							NumberUnavailable:      1,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.DaemonSet{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "meshnet",
							Namespace: "meshnet",
						},
						Status: appsv1.DaemonSetStatus{
							NumberReady:            1,
							DesiredNumberScheduled: 1,
							NumberUnavailable:      0,
						},
					},
				}})
				return true, f, nil
			}
			ki.PrependWatchReactor("daemonsets", reaction)
			tt.m.SetKClient(ki)
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)
			err := tt.m.Deploy(context.Background())
			if s := errdiff.Substring(err, tt.dErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if err != nil {
				return
			}
			if tt.ctx == nil {
				tt.ctx = context.Background()
			}
			err = tt.m.Healthy(tt.ctx)
			if s := errdiff.Substring(err, tt.hErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func TestIxiaTGSpec(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deploymentName := "foo"
	deploymentNS := "ixiatg-op-system"
	var replicas int32 = 2
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: deploymentNS,
		},
	}
	tests := []struct {
		desc        string
		i           *IxiaTGSpec
		resp        []fexec.Response
		dErr        string
		hErr        string
		ctx         context.Context
		mockKClient func(*fake.Clientset)
	}{{
		desc: "2 replicas",
		i: &IxiaTGSpec{
			Operator:  "/path/to/operator.yaml",
			ConfigMap: "/path/to/configmap.yaml",
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", "/path/to/operator.yaml"}},
			{Cmd: "kubectl", Args: []string{"apply", "-f", "/path/to/configmap.yaml"}},
		},

		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: replicas,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   replicas,
							ReadyReplicas:       replicas,
							Replicas:            replicas,
							UnavailableReplicas: 0,
							UpdatedReplicas:     replicas,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "1 replica - data over files",
		i: &IxiaTGSpec{
			OperatorData:  []byte("some fake data"),
			ConfigMapData: []byte("some fake data"),
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ".*.yaml"}},
			{Cmd: "kubectl", Args: []string{"apply", "-f", ".*.yaml"}},
		},
	}, {
		desc: "no operator",
		i: &IxiaTGSpec{
			ConfigMap: "/path/to/configmap.yaml",
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "no operator file found"},
		},
		dErr: "no operator file found",
	}, {
		desc: "no configmap",
		i: &IxiaTGSpec{
			Operator: "/path/to/operator.yaml",
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", "/path/to/operator.yaml"}},
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "operator deploy error",
		i:    &IxiaTGSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "failed to apply operator"},
		},

		dErr: "failed to apply operator",
	}, {
		desc: "configmap deploy error",
		i: &IxiaTGSpec{
			ConfigMap: "/path/to/configmap.yaml",
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
			{Cmd: "kubectl", Args: []string{"apply", "-f", "/path/to/configmap.yaml"}, Err: "failed to apply configmap"},
		},
		dErr: "failed to apply configmap",
	}, {
		desc: "context canceled",
		i:    &IxiaTGSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		ctx:  canceledCtx,
		hErr: "context canceled",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			ki := fake.NewSimpleClientset(d)
			if tt.mockKClient != nil {
				tt.mockKClient(ki)
			}
			tt.i.SetKClient(ki)

			err := tt.i.Deploy(context.Background())
			if s := errdiff.Substring(err, tt.dErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if err != nil {
				return
			}
			if tt.ctx == nil {
				tt.ctx = context.Background()
			}
			err = tt.i.Healthy(tt.ctx)
			if s := errdiff.Substring(err, tt.hErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func TestSRLinuxSpec(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deploymentName := "foo"
	deploymentNS := "srlinux-controller"
	var replicas int32 = 2
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: deploymentNS,
		},
	}
	tests := []struct {
		desc        string
		srl         *SRLinuxSpec
		resp        []fexec.Response
		dErr        string
		hErr        string
		ctx         context.Context
		mockKClient func(*fake.Clientset)
	}{{
		desc: "1 replica",
		srl:  &SRLinuxSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "2 replicas - data over file",
		srl: &SRLinuxSpec{
			OperatorData: []byte("some fake data"),
		},
		resp: []fexec.Response{
			// BUG: Should check to see if the file has the right contents
			{Cmd: "kubectl", Args: []string{"apply", "-f", ".*.yaml"}},
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: replicas,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   replicas,
							ReadyReplicas:       replicas,
							Replicas:            replicas,
							UnavailableReplicas: 0,
							UpdatedReplicas:     replicas,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "operator deploy error",
		srl:  &SRLinuxSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "failed to apply operator"},
		},
		dErr: "failed to apply operator",
	}, {
		desc: "context canceled",
		srl:  &SRLinuxSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},
		ctx:  canceledCtx,
		hErr: "context canceled",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			ki := fake.NewSimpleClientset(d)
			if tt.mockKClient != nil {
				tt.mockKClient(ki)
			}
			tt.srl.SetKClient(ki)

			err := tt.srl.Deploy(context.Background())
			if s := errdiff.Substring(err, tt.dErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if err != nil {
				return
			}
			if tt.ctx == nil {
				tt.ctx = context.Background()
			}
			err = tt.srl.Healthy(tt.ctx)
			if s := errdiff.Substring(err, tt.hErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func TestCEOSLabSpec(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deploymentName := "foo"
	deploymentNS := "arista-ceoslab-operator-system"
	var replicas int32 = 2
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: deploymentNS,
		},
	}
	tests := []struct {
		desc        string
		ceos        *CEOSLabSpec
		resp        []fexec.Response
		dErr        string
		hErr        string
		ctx         context.Context
		mockKClient func(*fake.Clientset)
	}{{
		desc: "1 replica",
		ceos: &CEOSLabSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},

		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "2 replicas - data over file",
		ceos: &CEOSLabSpec{
			OperatorData: []byte("some fake data"),
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ".*.yaml"}},
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: replicas,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   replicas,
							ReadyReplicas:       replicas,
							Replicas:            replicas,
							UnavailableReplicas: 0,
							UpdatedReplicas:     replicas,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "operator deploy error",
		ceos: &CEOSLabSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "failed to apply operator"},
		},

		dErr: "failed to apply operator",
	}, {
		desc: "context canceled",
		ceos: &CEOSLabSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},

		ctx:  canceledCtx,
		hErr: "context canceled",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			ki := fake.NewSimpleClientset(d)
			if tt.mockKClient != nil {
				tt.mockKClient(ki)
			}
			tt.ceos.SetKClient(ki)
			err := tt.ceos.Deploy(context.Background())
			if s := errdiff.Substring(err, tt.dErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if err != nil {
				return
			}
			if tt.ctx == nil {
				tt.ctx = context.Background()
			}
			err = tt.ceos.Healthy(tt.ctx)
			if s := errdiff.Substring(err, tt.hErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func TestLemmingSpec(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deploymentName := "foo"
	deploymentNS := "lemming-operator"
	var replicas int32 = 2
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: deploymentNS,
		},
	}
	tests := []struct {
		desc        string
		lemming     *LemmingSpec
		resp        []fexec.Response
		dErr        string
		hErr        string
		ctx         context.Context
		mockKClient func(*fake.Clientset)
	}{{
		desc:    "1 replica",
		lemming: &LemmingSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},

		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "2 replicas - data over file",
		lemming: &LemmingSpec{
			OperatorData: []byte("some fake data"),
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ".*.yaml"}},
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: replicas,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   replicas,
							ReadyReplicas:       replicas,
							Replicas:            replicas,
							UnavailableReplicas: 0,
							UpdatedReplicas:     replicas,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc:    "operator deploy error",
		lemming: &LemmingSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "failed to apply operator"},
		},

		dErr: "failed to apply operator",
	}, {
		desc:    "context canceled",
		lemming: &LemmingSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},

		ctx:  canceledCtx,
		hErr: "context canceled",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			ki := fake.NewSimpleClientset(d)
			if tt.mockKClient != nil {
				tt.mockKClient(ki)
			}
			tt.lemming.SetKClient(ki)
			err := tt.lemming.Deploy(context.Background())
			if s := errdiff.Substring(err, tt.dErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if err != nil {
				return
			}
			if tt.ctx == nil {
				tt.ctx = context.Background()
			}
			err = tt.lemming.Healthy(tt.ctx)
			if s := errdiff.Substring(err, tt.hErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func TestCdnosSpec(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deploymentName := "foo"
	deploymentNS := "cdnos-operator"
	var replicas int32 = 2
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: deploymentNS,
		},
	}
	tests := []struct {
		desc        string
		cdnos       *CdnosSpec
		resp        []fexec.Response
		dErr        string
		hErr        string
		ctx         context.Context
		mockKClient func(*fake.Clientset)
	}{{
		desc:  "1 replica",
		cdnos: &CdnosSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},

		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: 1,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   1,
							ReadyReplicas:       1,
							Replicas:            1,
							UnavailableReplicas: 0,
							UpdatedReplicas:     1,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc: "2 replicas - data over file",
		cdnos: &CdnosSpec{
			OperatorData: []byte("some fake data"),
		},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ".*.yaml"}},
		},
		mockKClient: func(k *fake.Clientset) {
			reaction := func(action ktest.Action) (handled bool, ret watch.Interface, err error) {
				f := newFakeWatch([]watch.Event{{
					Type: watch.Added,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   0,
							ReadyReplicas:       0,
							Replicas:            0,
							UnavailableReplicas: replicas,
							UpdatedReplicas:     0,
						},
					},
				}, {
					Type: watch.Modified,
					Object: &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      deploymentName,
							Namespace: deploymentNS,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: &replicas,
						},
						Status: appsv1.DeploymentStatus{
							AvailableReplicas:   replicas,
							ReadyReplicas:       replicas,
							Replicas:            replicas,
							UnavailableReplicas: 0,
							UpdatedReplicas:     replicas,
						},
					},
				}})
				return true, f, nil
			}
			k.PrependWatchReactor("deployments", reaction)
		},
	}, {
		desc:  "operator deploy error",
		cdnos: &CdnosSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}, Err: "failed to apply operator"},
		},

		dErr: "failed to apply operator",
	}, {
		desc:  "context canceled",
		cdnos: &CdnosSpec{},
		resp: []fexec.Response{
			{Cmd: "kubectl", Args: []string{"apply", "-f", ""}},
		},

		ctx:  canceledCtx,
		hErr: "context canceled",
	}}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if verbose {
				fexec.LogCommand = func(s string) {
					t.Logf("%s: %s", tt.desc, s)
				}
			}
			cmds := fexec.Commands(tt.resp)
			kexec.Command = cmds.Command
			defer checkCmds(t, cmds)

			ki := fake.NewSimpleClientset(d)
			if tt.mockKClient != nil {
				tt.mockKClient(ki)
			}
			tt.cdnos.SetKClient(ki)
			err := tt.cdnos.Deploy(context.Background())
			if s := errdiff.Substring(err, tt.dErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
			if err != nil {
				return
			}
			if tt.ctx == nil {
				tt.ctx = context.Background()
			}
			err = tt.cdnos.Healthy(tt.ctx)
			if s := errdiff.Substring(err, tt.hErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func checkCmds(t *testing.T, cmds *fexec.Command) {
	t.Helper()
	if err := cmds.Done(); err != nil {
		t.Errorf("%v", err)
	}
}

type mockCluster struct {
	deployErr  error
	deleteErr  error
	healthyErr error
	name       string
}

func (m *mockCluster) Deploy(context.Context) error         { return m.deployErr }
func (m *mockCluster) Delete() error                        { return m.deleteErr }
func (m *mockCluster) Healthy() error                       { return m.healthyErr }
func (m *mockCluster) GetName() string                      { return m.name }
func (m *mockCluster) GetDockerNetworkResourceName() string { return "network" }
func (m *mockCluster) Apply([]byte) error                   { return nil }

// mockComponent records when it ran and can stall, so tests can tell
// concurrent execution from sequential execution.
type mockComponent struct {
	deployErr  error
	healthyErr error

	// deployDelay and healthyDelay stall the respective call.  A stalled call
	// returns early if its context is canceled, reporting the context error,
	// which is how the timeout cases are exercised.
	deployDelay  time.Duration
	healthyDelay time.Duration

	// onDeploy, if set, is called at the start of Deploy with the context the
	// component was given.
	onDeploy func(context.Context)

	mu          sync.Mutex
	deployStart time.Time
	deployEnd   time.Time
}

func (m *mockComponent) Deploy(ctx context.Context) error {
	if m.onDeploy != nil {
		m.onDeploy(ctx)
	}
	m.mu.Lock()
	m.deployStart = time.Now()
	m.mu.Unlock()
	if err := stall(ctx, m.deployDelay); err != nil {
		return err
	}
	m.mu.Lock()
	m.deployEnd = time.Now()
	m.mu.Unlock()
	return m.deployErr
}

func (m *mockComponent) Healthy(ctx context.Context) error {
	if err := stall(ctx, m.healthyDelay); err != nil {
		return err
	}
	return m.healthyErr
}

func (m *mockComponent) SetKClient(kubernetes.Interface) {}

func (m *mockComponent) window() (time.Time, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deployStart, m.deployEnd
}

// stall waits for d, or until ctx ends.
func stall(ctx context.Context, d time.Duration) error {
	if d == 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type mockIngress struct {
	deployErr  error
	healthyErr error
}

func (m *mockIngress) Deploy(context.Context) error        { return m.deployErr }
func (m *mockIngress) SetKClient(kubernetes.Interface)     {}
func (m *mockIngress) Healthy(context.Context) error       { return m.healthyErr }
func (m *mockIngress) SetRCfg(*rest.Config)                {}
func (m *mockIngress) SetDockerNetworkResourceName(string) {}

// mockIngressComponent adapts mockComponent to the Ingress interface.
type mockIngressComponent struct {
	*mockComponent
}

func (m *mockIngressComponent) SetRCfg(*rest.Config)                {}
func (m *mockIngressComponent) SetDockerNetworkResourceName(string) {}

type mockCNI struct {
	deployErr  error
	healthyErr error
}

func (m *mockCNI) Deploy(context.Context) error    { return m.deployErr }
func (m *mockCNI) SetKClient(kubernetes.Interface) {}
func (m *mockCNI) Healthy(context.Context) error   { return m.healthyErr }

type mockController struct {
	deployErr  error
	healthyErr error
}

func (m *mockController) Deploy(context.Context) error    { return m.deployErr }
func (m *mockController) SetKClient(kubernetes.Interface) {}
func (m *mockController) Healthy(context.Context) error   { return m.healthyErr }

func TestDeploymentHealthy(t *testing.T) {
	tests := []struct {
		name    string
		d       *Deployment
		wantErr bool
	}{
		{
			name: "healthy",
			d: &Deployment{
				Cluster: &mockCluster{},
				Ingress: &mockIngress{},
				CNI:     &mockCNI{},
				Controllers: []Controller{
					&mockController{},
				},
			},
			wantErr: false,
		},
		{
			name: "cluster unhealthy",
			d: &Deployment{
				Cluster: &mockCluster{healthyErr: errors.New("cluster unhealthy")},
			},
			wantErr: true,
		},
		{
			name: "ingress unhealthy",
			d: &Deployment{
				Cluster: &mockCluster{},
				Ingress: &mockIngress{healthyErr: errors.New("ingress unhealthy")},
			},
			wantErr: true,
		},
		{
			name: "cni unhealthy",
			d: &Deployment{
				Cluster: &mockCluster{},
				Ingress: &mockIngress{},
				CNI:     &mockCNI{healthyErr: errors.New("cni unhealthy")},
			},
			wantErr: true,
		},
		{
			name: "controller unhealthy",
			d: &Deployment{
				Cluster: &mockCluster{},
				Ingress: &mockIngress{},
				CNI:     &mockCNI{},
				Controllers: []Controller{
					&mockController{healthyErr: errors.New("controller unhealthy")},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.d.Healthy(context.Background()); (err != nil) != tt.wantErr {
				t.Errorf("Deployment.Healthy() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestDeploymentEvent(t *testing.T) {
	d := &Deployment{
		Cluster: &KindSpec{},
		Ingress: &MetalLBSpec{},
		CNI:     &MeshnetSpec{},
		Controllers: []Controller{
			&CEOSLabSpec{},
			&IxiaTGSpec{},
			&SRLinuxSpec{},
			&LemmingSpec{},
			&CdnosSpec{},
		},
	}
	got := d.event()
	want := &epb.Cluster{
		Cluster: epb.Cluster_CLUSTER_TYPE_KIND,
		Ingress: epb.Cluster_INGRESS_TYPE_METALLB,
		Cni:     epb.Cluster_CNI_TYPE_MESHNET,
		Controllers: []epb.Cluster_ControllerType{
			epb.Cluster_CONTROLLER_TYPE_CEOSLAB,
			epb.Cluster_CONTROLLER_TYPE_IXIATG,
			epb.Cluster_CONTROLLER_TYPE_SRLINUX,
			epb.Cluster_CONTROLLER_TYPE_LEMMING,
			epb.Cluster_CONTROLLER_TYPE_CDNOS,
		},
	}
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("Deployment.event() mismatch (-want +got):\n%s", diff)
	}
}

func TestCheckDependencies(t *testing.T) {
	origExecLookPath := execLookPath
	defer func() { execLookPath = origExecLookPath }()

	tests := []struct {
		name     string
		lookPath func(string) (string, error)
		wantErr  bool
	}{
		{
			name: "all dependencies present",
			lookPath: func(string) (string, error) {
				return "/bin/path", nil
			},
			wantErr: false,
		},
		{
			name: "dependency missing",
			lookPath: func(file string) (string, error) {
				if file == "kubectl" {
					return "", errors.New("not found")
				}
				return "/bin/path", nil
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			execLookPath = tt.lookPath
			d := &Deployment{}
			if err := d.checkDependencies(); (err != nil) != tt.wantErr {
				t.Errorf("Deployment.checkDependencies() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateClusterVersion(t *testing.T) {
	tests := []struct {
		desc          string
		cluster       Cluster
		serverVersion string
		wantErr       string
	}{{
		desc:          "kubeadm default matching version",
		cluster:       &KubeadmSpec{},
		serverVersion: defaultKubernetesVersion,
	}, {
		desc: "kubeadm custom matching version",
		cluster: &KubeadmSpec{
			KubernetesVersion: "v1.35.8",
		},
		serverVersion: "v1.35.8",
	}, {
		desc: "kubeadm version mismatch",
		cluster: &KubeadmSpec{
			KubernetesVersion: "v1.36.1",
		},
		serverVersion: "v1.26.0",
		wantErr:       "cluster server version mismatch: got v1.26.0, want v1.36.1",
	}, {
		desc:          "kind default matching version",
		cluster:       &KindSpec{},
		serverVersion: extractVersionFromImage(defaultKindNodeImage),
	}, {
		desc: "kind image matching version",
		cluster: &KindSpec{
			Image: "kindest/node:v1.36.1@sha256:3489c7674813ba5d8b1a9977baea8a6e553784dab7b84759d1014dbd78f7ebd5",
		},
		serverVersion: "v1.36.1",
	}, {
		desc: "kind image version mismatch",
		cluster: &KindSpec{
			Image: "kindest/node:v1.36.1",
		},
		serverVersion: "v1.26.0",
		wantErr:       "cluster server version mismatch: got v1.26.0, want v1.36.1",
	}, {
		desc:          "external cluster skipped",
		cluster:       &ExternalSpec{},
		serverVersion: "v1.26.0",
	}}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			kClient := fake.NewSimpleClientset()
			if fakeDisc, ok := kClient.Discovery().(*fakediscovery.FakeDiscovery); ok {
				fakeDisc.FakedServerVersion = &kversion.Info{
					GitVersion: tt.serverVersion,
				}
			}
			d := &Deployment{
				Cluster: tt.cluster,
			}
			err := d.validateClusterVersion(kClient)
			if s := errdiff.Substring(err, tt.wantErr); s != "" {
				t.Fatalf("unexpected error: %s", s)
			}
		})
	}
}

func TestExtractVersionFromImage(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{{
		input: "kindest/node:v1.36.1",
		want:  "v1.36.1",
	}, {
		input: "kindest/node:v1.36.1@sha256:3489c7674813ba5d8b1a9977baea8a6e553784dab7b84759d1014dbd78f7ebd5",
		want:  "v1.36.1",
	}, {
		input: "us-west1-docker.pkg.dev/kne-external/kne/kindest/node:v1.36.1",
		want:  "v1.36.1",
	}, {
		input: "kindest/node:1.36.1",
		want:  "v1.36.1",
	}, {
		input: "kindest/node:latest",
		want:  "",
	}, {
		input: "",
		want:  "",
	}}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := extractVersionFromImage(tt.input)
			if got != tt.want {
				t.Errorf("extractVersionFromImage(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestControllerName(t *testing.T) {
	for _, tt := range []struct {
		c    Controller
		want string
	}{
		{c: &CEOSLabSpec{}, want: "CEOSLab controller"},
		{c: &SRLinuxSpec{}, want: "SRLinux controller"},
		{c: &IxiaTGSpec{}, want: "IxiaTG controller"},
		{c: &LemmingSpec{}, want: "Lemming controller"},
		{c: &CdnosSpec{}, want: "Cdnos controller"},
		{c: &mockController{}, want: "mockController controller"},
	} {
		if got := controllerName(tt.c); got != tt.want {
			t.Errorf("controllerName(%T) = %q, want %q", tt.c, got, tt.want)
		}
	}
}

// TestDeployComponentsConcurrent checks that the components really do overlap,
// rather than each waiting for the previous one to report healthy.
func TestDeployComponentsConcurrent(t *testing.T) {
	const delay = 200 * time.Millisecond

	ingress := &mockComponent{deployDelay: delay, healthyDelay: delay}
	cni := &mockComponent{deployDelay: delay, healthyDelay: delay}
	ctrl1 := &mockComponent{deployDelay: delay, healthyDelay: delay}
	ctrl2 := &mockComponent{deployDelay: delay, healthyDelay: delay}

	d := &Deployment{
		Ingress:     &mockIngressComponent{ingress},
		CNI:         cni,
		Controllers: []Controller{ctrl1, ctrl2},
	}

	start := time.Now()
	if err := d.deployComponents(context.Background()); err != nil {
		t.Fatalf("deployComponents() error = %v, want nil", err)
	}
	elapsed := time.Since(start)

	// Serialized this would be 4 components x 2 delays = 8*delay. Concurrent
	// it is ~2*delay. Allow generous slack so the test is not timing flaky;
	// it only needs to distinguish 2 from 8.
	if max := 5 * delay; elapsed > max {
		t.Errorf("deployComponents() took %v, want under %v: components do not appear to overlap", elapsed, max)
	}

	// Every component should have been deploying at the same moment.
	var latestStart, earliestEnd time.Time
	for _, m := range []*mockComponent{ingress, cni, ctrl1, ctrl2} {
		s, e := m.window()
		if s.IsZero() || e.IsZero() {
			t.Fatalf("component never deployed: start %v end %v", s, e)
		}
		if s.After(latestStart) {
			latestStart = s
		}
		if earliestEnd.IsZero() || e.Before(earliestEnd) {
			earliestEnd = e
		}
	}
	if !latestStart.Before(earliestEnd) {
		t.Errorf("deploys did not overlap: last started at %v, first finished at %v", latestStart, earliestEnd)
	}
}

func TestDeployComponents(t *testing.T) {
	deployErr := errors.New("deploy failed")
	healthyErr := errors.New("not healthy")

	for _, tt := range []struct {
		name string
		d    *Deployment
		// wantErr is a substring the error must contain, "" means no error.
		wantErr string
	}{
		{
			name: "all healthy",
			d: &Deployment{
				Ingress:     &mockIngressComponent{&mockComponent{}},
				CNI:         &mockComponent{},
				Controllers: []Controller{&mockComponent{}},
			},
		},
		{
			name: "no controllers",
			d: &Deployment{
				Ingress: &mockIngressComponent{&mockComponent{}},
				CNI:     &mockComponent{},
			},
		},
		{
			name: "ingress deploy fails",
			d: &Deployment{
				Ingress: &mockIngressComponent{&mockComponent{deployErr: deployErr}},
				CNI:     &mockComponent{},
			},
			wantErr: "failed to deploy ingress",
		},
		{
			name: "cni unhealthy",
			d: &Deployment{
				Ingress: &mockIngressComponent{&mockComponent{}},
				CNI:     &mockComponent{healthyErr: healthyErr},
			},
			wantErr: "failed to check if CNI is healthy",
		},
		{
			// The failing component must name itself, even though the others
			// are cancelled at the same time.
			name: "controller failure is attributed",
			d: &Deployment{
				Ingress: &mockIngressComponent{&mockComponent{}},
				CNI:     &mockComponent{},
				Controllers: []Controller{
					&mockComponent{healthyDelay: time.Hour},
					&mockComponent{deployErr: deployErr},
				},
			},
			wantErr: "failed to deploy mockComponent controller",
		},
		{
			// A nil component is skipped rather than panicking.
			name: "nil cni",
			d: &Deployment{
				Ingress: &mockIngressComponent{&mockComponent{}},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.d.deployComponents(context.Background())
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("deployComponents() error = %v, want nil", err)
			case tt.wantErr != "" && err == nil:
				t.Errorf("deployComponents() error = nil, want error containing %q", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Errorf("deployComponents() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestDeployComponentsTimeouts covers the two ways a deployment can run out of
// time, and checks the errors say which one happened.
func TestDeployComponentsTimeouts(t *testing.T) {
	origHealthTimeout := healthTimeout
	defer func() { healthTimeout = origHealthTimeout }()

	t.Run("component exceeds its own health budget", func(t *testing.T) {
		healthTimeout = 100 * time.Millisecond
		d := &Deployment{
			Ingress: &mockIngressComponent{&mockComponent{}},
			CNI:     &mockComponent{healthyDelay: time.Hour},
			// Overall budget is far larger, so only the CNI's own budget
			// can be what expired.
			Timeout: time.Minute,
		}
		err := d.deployComponents(context.Background())
		if err == nil {
			t.Fatalf("deployComponents() error = nil, want a timeout")
		}
		if want := "CNI was not healthy within"; !strings.Contains(err.Error(), want) {
			t.Errorf("deployComponents() error = %v, want it to contain %q", err, want)
		}
	})

	t.Run("overall timeout expires", func(t *testing.T) {
		// A Deploy that hangs is not covered by the per-component health
		// budget, so only the overall timeout can stop it.
		healthTimeout = time.Hour
		d := &Deployment{
			Ingress: &mockIngressComponent{&mockComponent{deployDelay: time.Hour}},
			CNI:     &mockComponent{},
			Timeout: 100 * time.Millisecond,
		}
		start := time.Now()
		err := d.deployComponents(context.Background())
		if err == nil {
			t.Fatalf("deployComponents() error = nil, want a timeout")
		}
		if want := "overall deployment timeout"; !strings.Contains(err.Error(), want) {
			t.Errorf("deployComponents() error = %v, want it to contain %q", err, want)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Errorf("deployComponents() took %v, want it to give up promptly", elapsed)
		}
	})
}

// TestDeployComponentsLabelsCommands checks that each component is given a
// context labelled with its own name, so that the kubectl output of several
// components deploying at once can be told apart.
func TestDeployComponentsLabelsCommands(t *testing.T) {
	var mu sync.Mutex
	got := map[string]bool{}
	record := func(ctx context.Context) {
		mu.Lock()
		defer mu.Unlock()
		got[run.Label(ctx)] = true
	}

	d := &Deployment{
		Ingress: &mockIngressComponent{&mockComponent{onDeploy: record}},
		CNI:     &mockComponent{onDeploy: record},
		Controllers: []Controller{
			&mockComponent{onDeploy: record},
		},
	}
	if err := d.deployComponents(context.Background()); err != nil {
		t.Fatalf("deployComponents() error = %v, want nil", err)
	}

	want := map[string]bool{
		"ingress":                  true,
		"CNI":                      true,
		"mockComponent controller": true,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("command labels mismatch (-want +got):\n%s", diff)
	}
}

func TestKindSpecSetPIDMaxScriptFail(t *testing.T) {
	origKindConfigDir := kindConfigDir
	defer func() { kindConfigDir = origKindConfigDir }()
	kindConfigDir = filepath.Join(t.TempDir(), "kne")

	tmpDir := t.TempDir()
	fakeScript := filepath.Join(tmpDir, "set_pid_max.sh")
	if err := os.WriteFile(fakeScript, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	origScript := setPIDMaxScript
	defer func() { setPIDMaxScript = origScript }()
	setPIDMaxScript = fakeScript

	k := &KindSpec{
		Name: "test",
	}
	resp := []fexec.Response{
		{Cmd: "kind", Args: []string{"create", "cluster", "--name", "test", "--image", defaultKindNodeImage}},
		{Cmd: fakeScript, Err: "script failed", Stderr: "sudo: password required"},
	}
	cmds := fexec.Commands(resp)
	kexec.Command = cmds.Command
	defer checkCmds(t, cmds)

	err := k.Deploy(context.Background())
	wantErr := "failed to exec set_pid_max script: script failed: sudo: password required"
	if s := errdiff.Substring(err, wantErr); s != "" {
		t.Fatalf("unexpected error: %s", s)
	}
}
