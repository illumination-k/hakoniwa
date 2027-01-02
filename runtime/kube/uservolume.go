package kube

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/illumination-k/hakoniwa"
)

// The layout of a user volume, and where sandboxes have the parts of it. Both are
// a contract with whatever exchanges files with the sandboxes. Janitors delete what
// is in the directories of sessions, and nothing else.
const (
	sharedVolume = "shared" // the name of the volume in a Pod

	userSharedSubPath = "user-shared" // for all sessions, which cannot write to it
	sessionsSubPath   = "sessions"    // has every hakoniwa.SharedSubPath

	userSharedDir    = "/shared/user"
	sessionSharedDir = "/shared/session"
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
	if err == nil {
		err = r.config.checkUserVolume(claim)
	}
	if err != nil {
		return fmt.Errorf("kube: user volume %s: %w", name, err)
	}
	return nil
}

// checkUserVolume refuses a claim that Pods would wait for in vain, or that is
// not what the configuration describes. The size is not compared: claims can be
// expanded by hand, and the setting is only for new ones.
func (c Config) checkUserVolume(claim *corev1.PersistentVolumeClaim) error {
	// The sessions of another installation may have the same keys.
	if instance := claim.Labels[LabelInstance]; instance != c.InstanceID {
		return fmt.Errorf("it belongs to instance %q", instance)
	}
	// It stays as long as Pods use it, but no new ones can.
	if claim.DeletionTimestamp != nil {
		return fmt.Errorf("it is being deleted since %s", claim.DeletionTimestamp)
	}
	// Its volume is gone for good, so Pods would only run into the start timeout.
	if claim.Status.Phase == corev1.ClaimLost {
		return errors.New("it has lost its volume")
	}
	if mode := claim.Spec.VolumeMode; mode != nil && *mode != corev1.PersistentVolumeFilesystem {
		return fmt.Errorf("its volume mode is %s, not %s", *mode, corev1.PersistentVolumeFilesystem)
	}
	if modes := claim.Spec.AccessModes; !slices.Contains(modes, corev1.ReadWriteMany) {
		return fmt.Errorf("its access modes are %v, without %s", modes, corev1.ReadWriteMany)
	}
	class := ""
	if claim.Spec.StorageClassName != nil {
		class = *claim.Spec.StorageClassName
	}
	if class != c.UserVolumeStorageClass {
		return fmt.Errorf("its storage class is %q, not %q", class, c.UserVolumeStorageClass)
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

// addSharedMounts gives the sandbox its two directories of the user volume. They
// are outside the workspace, which is all that checkpoints and restores touch.
func addSharedMounts(pod *corev1.Pod, spec hakoniwa.SandboxSpec) {
	pod.Spec.Volumes = append(pod.Spec.Volumes, userVolumeSource(spec.Namespace))
	// By default, every start of a Pod changes the owner and mode of all files on
	// a volume that supports fsGroup, which takes longer the more sessions there
	// are. This only looks at its root. It has no effect on an emptyDir, so Pods
	// without the volume do not need it.
	pod.Spec.SecurityContext.FSGroupChangePolicy = new(corev1.FSGroupChangeOnRootMismatch)
	container := &pod.Spec.Containers[0]
	container.VolumeMounts = append(
		container.VolumeMounts,
		corev1.VolumeMount{Name: sharedVolume, MountPath: userSharedDir, SubPath: userSharedSubPath, ReadOnly: true},
		corev1.VolumeMount{Name: sharedVolume, MountPath: sessionSharedDir, SubPath: hakoniwa.SharedSubPath(spec.SessionKey, spec.Incarnation)},
	)
}

func userVolumeSource(namespace string) corev1.Volume {
	return corev1.Volume{
		Name:                  sharedVolume,
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: userVolumeName(namespace)},
	}
}

// sharedSubPath returns what addSharedMounts gave the sandbox, or nothing.
func sharedSubPath(pod *corev1.Pod) string {
	for i := range pod.Spec.Containers {
		for _, mount := range pod.Spec.Containers[i].VolumeMounts {
			if mount.Name == sharedVolume && mount.MountPath == sessionSharedDir {
				return mount.SubPath
			}
		}
	}
	return ""
}
