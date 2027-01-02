package kube

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// WorkspaceBacking is what the workspace of a sandbox is on.
type WorkspaceBacking string

// Workspace backings.
const (
	// BackingEphemeral is an emptyDir, which goes with the Pod.
	BackingEphemeral WorkspaceBacking = "ephemeral"
	// BackingUserVolume is a directory for every session on one ReadWriteMany
	// volume per Hakoniwa namespace. Nothing deletes the volumes or the
	// directories. All sandboxes of a session share the directory, also the two
	// that exist while one replaces the other: if a restore fails after it began
	// to extract, the sandbox that stays has lost its files.
	BackingUserVolume WorkspaceBacking = "user_volume"
)

// userVolumeName returns the name of the claim for a Hakoniwa namespace, which
// is always valid in one.
func userVolumeName(namespace string) string { return "hk-user-" + namespace }

// ensureUserVolume creates the claim unless it exists. It does not wait for a
// volume, as that may only be bound once a Pod uses it.
func (r *Runtime) ensureUserVolume(ctx context.Context, namespace string) error {
	name := userVolumeName(namespace)
	claim, err := r.claims.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		claim, err = r.claims.Create(ctx, r.config.userVolume(namespace), metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) { // another session was faster
			claim, err = r.claims.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return fmt.Errorf("kube: user volume %s: %w", name, err)
	}
	// The sessions of another installation may have the same keys.
	if instance := claim.Labels[LabelInstance]; instance != r.config.InstanceID {
		return fmt.Errorf("kube: user volume %s belongs to instance %q", name, instance)
	}
	return nil
}

func (c Config) userVolume(namespace string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		Name:        userVolumeName(namespace),
		Labels:      map[string]string{LabelInstance: c.InstanceID},
		Annotations: map[string]string{annotationNamespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			StorageClassName: &c.UserVolumeStorageClass,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: c.UserVolumeSize},
			},
		},
	}
}

// useUserVolume moves the workspace of a Pod to the directory of its session.
func useUserVolume(pod *corev1.Pod, spec hakoniwa.SandboxSpec) {
	const workspace = "workspace"
	for i := range pod.Spec.Volumes {
		if volume := &pod.Spec.Volumes[i]; volume.Name == workspace {
			*volume = corev1.Volume{Name: workspace, PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: userVolumeName(spec.Namespace),
			}}
		}
	}
	container := &pod.Spec.Containers[0]
	for i := range container.VolumeMounts {
		if mount := &container.VolumeMounts[i]; mount.Name == workspace {
			mount.SubPath = "sessions/" + spec.SessionKey
		}
	}
	container.Env = append(container.Env, corev1.EnvVar{Name: agentapi.EnvWorkspaceReused, Value: "true"})
}
