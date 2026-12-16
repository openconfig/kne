package node

import (
	"fmt"

	tpb "github.com/openconfig/kne/proto/topo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/pointer"
)

// PodSidecarPatch holds generic sidecar containers, volumes, and PID sharing
// derived from topo.Config for direct Pods and native vendor CRDs.
type PodSidecarPatch struct {
	ShareProcessNamespace *bool              `json:"shareProcessNamespace,omitempty"`
	Containers            []corev1.Container `json:"containers,omitempty"`
	InitContainers        []corev1.Container `json:"initContainers,omitempty"`
	Volumes               []corev1.Volume    `json:"volumes,omitempty"`
}

// BuildSidecarPatch converts generic topo.Config sidecar fields into a
// Kubernetes PodSidecarPatch. Returns (nil, false) when no sidecar fields are set.
func BuildSidecarPatch(cfg *tpb.Config) (*PodSidecarPatch, bool) {
	if cfg == nil {
		return nil, false
	}
	if len(cfg.GetSidecars()) == 0 && len(cfg.GetInitContainers()) == 0 && len(cfg.GetVolumes()) == 0 && !cfg.GetShareProcessNamespace() {
		return nil, false
	}
	patch := &PodSidecarPatch{}
	if cfg.GetShareProcessNamespace() {
		patch.ShareProcessNamespace = pointer.Bool(true)
	}
	for _, v := range cfg.GetVolumes() {
		vol := corev1.Volume{Name: v.GetName()}
		if v.GetSecretName() != "" {
			vol.VolumeSource = corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: v.GetSecretName()},
			}
		} else {
			vol.VolumeSource = corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			}
		}
		patch.Volumes = append(patch.Volumes, vol)
	}
	for _, sc := range cfg.GetSidecars() {
		patch.Containers = append(patch.Containers, toK8sContainer(sc))
	}
	for _, ic := range cfg.GetInitContainers() {
		patch.InitContainers = append(patch.InitContainers, toK8sContainer(ic))
	}
	return patch, true
}

func toK8sContainer(c *tpb.Container) corev1.Container {
	kc := corev1.Container{
		Name:            c.GetName(),
		Image:           c.GetImage(),
		Command:         c.GetCommand(),
		Args:            c.GetArgs(),
		Env:             ToEnvVar(c.GetEnv()),
		ImagePullPolicy: corev1.PullIfNotPresent,
	}
	if c.GetPrivileged() {
		kc.SecurityContext = &corev1.SecurityContext{
			Privileged: pointer.Bool(true),
		}
	}
	for _, vm := range c.GetVolumeMounts() {
		kc.VolumeMounts = append(kc.VolumeMounts, corev1.VolumeMount{
			Name:      vm.GetName(),
			MountPath: vm.GetMountPath(),
			SubPath:   vm.GetSubPath(),
			ReadOnly:  vm.GetReadOnly(),
		})
	}
	return kc
}

// ApplySidecarPatch appends any generic sidecars, volumes, and
// shareProcessNamespace from cfg directly onto pod.
func ApplySidecarPatch(pod *corev1.Pod, cfg *tpb.Config) {
	patch, ok := BuildSidecarPatch(cfg)
	if !ok || pod == nil {
		return
	}
	if patch.ShareProcessNamespace != nil {
		pod.Spec.ShareProcessNamespace = patch.ShareProcessNamespace
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, patch.Volumes...)
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, patch.InitContainers...)
	pod.Spec.Containers = append(pod.Spec.Containers, patch.Containers...)
}

// ApplySidecarPatchToUnstructured sets spec.extraContainers, spec.extraVolumes,
// and spec.shareProcessNamespace on an unstructured vendor CRD object so KNE
// does not depend on vendor operator Go API types that define them.
func ApplySidecarPatchToUnstructured(obj map[string]any, cfg *tpb.Config) (bool, error) {
	patch, ok := BuildSidecarPatch(cfg)
	if !ok || obj == nil {
		return false, nil
	}
	if len(patch.Containers) > 0 {
		items := make([]any, 0, len(patch.Containers))
		for i := range patch.Containers {
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&patch.Containers[i])
			if err != nil {
				return false, fmt.Errorf("converting sidecar container %q: %w", patch.Containers[i].Name, err)
			}
			items = append(items, m)
		}
		if err := unstructured.SetNestedSlice(obj, items, "spec", "extraContainers"); err != nil {
			return false, fmt.Errorf("setting spec.extraContainers: %w", err)
		}
	}
	if len(patch.InitContainers) > 0 {
		items := make([]any, 0, len(patch.InitContainers))
		for i := range patch.InitContainers {
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&patch.InitContainers[i])
			if err != nil {
				return false, fmt.Errorf("converting init container %q: %w", patch.InitContainers[i].Name, err)
			}
			items = append(items, m)
		}
		if err := unstructured.SetNestedSlice(obj, items, "spec", "extraInitContainers"); err != nil {
			return false, fmt.Errorf("setting spec.extraInitContainers: %w", err)
		}
	}
	if len(patch.Volumes) > 0 {
		items := make([]any, 0, len(patch.Volumes))
		for i := range patch.Volumes {
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&patch.Volumes[i])
			if err != nil {
				return false, fmt.Errorf("converting sidecar volume %q: %w", patch.Volumes[i].Name, err)
			}
			items = append(items, m)
		}
		if err := unstructured.SetNestedSlice(obj, items, "spec", "extraVolumes"); err != nil {
			return false, fmt.Errorf("setting spec.extraVolumes: %w", err)
		}
	}
	if patch.ShareProcessNamespace != nil && *patch.ShareProcessNamespace {
		if err := unstructured.SetNestedField(obj, true, "spec", "shareProcessNamespace"); err != nil {
			return false, fmt.Errorf("setting spec.shareProcessNamespace: %w", err)
		}
	}
	return true, nil
}
