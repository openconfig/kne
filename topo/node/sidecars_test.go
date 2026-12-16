package node

import (
	"testing"

	tpb "github.com/openconfig/kne/proto/topo"
	corev1 "k8s.io/api/core/v1"
)

func TestApplySidecarsToPod(t *testing.T) {
	cfg := &tpb.Config{
		ShareProcessNamespace: true,
		Volumes: []*tpb.Volume{
			{Name: "sidecar-certs", SecretName: "test-sidecar-certs"},
			{Name: "sidecar-cfg", EmptyDir: true},
		},
		InitContainers: []*tpb.Container{
			{Name: "copy-helper", Image: "example.com/helper:v1", Command: []string{"/helper", "--copy"}},
		},
		Sidecars: []*tpb.Container{
			{
				Name:       "agent",
				Image:      "example.com/sidecar:v1",
				Command:    []string{"/bin/agent", "--flag=value"},
				Privileged: true,
				VolumeMounts: []*tpb.VolumeMount{
					{Name: "sidecar-certs", MountPath: "/etc/certs", ReadOnly: true},
				},
			},
		},
	}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "switch"}},
		},
	}
	ApplySidecarPatch(pod, cfg)
	if pod.Spec.ShareProcessNamespace == nil || !*pod.Spec.ShareProcessNamespace {
		t.Fatalf("expected ShareProcessNamespace=true")
	}
	if len(pod.Spec.Containers) != 2 || pod.Spec.Containers[1].Name != "agent" {
		t.Fatalf("unexpected containers: %+v", pod.Spec.Containers)
	}
	if len(pod.Spec.Volumes) != 2 {
		t.Fatalf("unexpected volumes: %+v", pod.Spec.Volumes)
	}
}

func TestApplySidecarPatchToUnstructured(t *testing.T) {
	cfg := &tpb.Config{
		ShareProcessNamespace: true,
		Volumes: []*tpb.Volume{
			{Name: "sidecar-certs", SecretName: "test-sidecar-certs"},
		},
		InitContainers: []*tpb.Container{
			{Name: "copy-helper", Image: "example.com/helper:v1", Command: []string{"/helper", "--copy"}},
		},
		Sidecars: []*tpb.Container{
			{Name: "agent", Image: "example.com/sidecar:v1", Command: []string{"/bin/agent"}},
		},
	}
	obj := map[string]any{"spec": map[string]any{}}
	applied, err := ApplySidecarPatchToUnstructured(obj, cfg)
	if err != nil || !applied {
		t.Fatalf("ApplySidecarPatchToUnstructured() = (%v, %v), want (true, nil)", applied, err)
	}
	spec := obj["spec"].(map[string]any)
	if len(spec["extraContainers"].([]any)) != 1 {
		t.Fatalf("expected 1 extraContainer, got %+v", spec["extraContainers"])
	}
	if len(spec["extraInitContainers"].([]any)) != 1 {
		t.Fatalf("expected 1 extraInitContainer, got %+v", spec["extraInitContainers"])
	}
	if len(spec["extraVolumes"].([]any)) != 1 {
		t.Fatalf("expected 1 extraVolume, got %+v", spec["extraVolumes"])
	}
	if share, _ := spec["shareProcessNamespace"].(bool); !share {
		t.Fatalf("expected shareProcessNamespace=true, got %+v", spec["shareProcessNamespace"])
	}
}
