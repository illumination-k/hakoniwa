package kube

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// sessionsDir is where a janitor has the directories it sweeps, each at its path on
// the volume.
const sessionsDir = "/" + sessionsSubPath

// CreateJanitor is for hakoniwa.SharedConfig. Like CreateSandbox, it waits until
// ctx ends, also for an earlier janitor of that namespace to disappear.
func (r *Runtime) CreateJanitor(ctx context.Context, spec hakoniwa.JanitorSpec) (*hakoniwa.SandboxRef, error) {
	// Unlike for a sandbox, a new volume would be of no use.
	claim, err := r.claims.Get(ctx, userVolumeName(spec.Namespace), metav1.GetOptions{})
	if err == nil {
		err = r.config.checkUserVolume(claim)
	}
	if err != nil {
		return nil, fmt.Errorf("kube: user volume %s: %w", userVolumeName(spec.Namespace), err)
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		pod, err := r.pods.Create(ctx, r.config.janitorPod(spec), metav1.CreateOptions{})
		if err == nil {
			return r.waitReady(ctx, pod, agentapi.Credentials{Token: spec.Token, SessionKey: spec.Name, Epoch: spec.Epoch})
		}
		if !apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("kube: create pod: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("kube: another pod %s does not go away: %w", spec.Name, ctx.Err())
		case <-ticker.C:
		}
	}
}

// ListJanitors is for hakoniwa.SharedConfig. It leaves out those of other
// instances.
func (r *Runtime) ListJanitors(ctx context.Context) ([]*hakoniwa.SandboxRef, error) {
	pods, err := r.pods.List(ctx, metav1.ListOptions{LabelSelector: LabelRole + "=" + RoleJanitor + "," + LabelInstance + "=" + r.config.InstanceID})
	if err != nil {
		return nil, fmt.Errorf("kube: list janitors: %w", err)
	}
	return newRefs(pods), nil
}

// janitorPod is as restricted as a sandbox, since it reads what sandboxes wrote. It
// has the directories to sweep and nothing else of the volume. Each is mounted in the
// same way as in its sandbox, so the janitor needs no access to the directories
// above, which the kubelet made.
func (c Config) janitorPod(spec hakoniwa.JanitorSpec) *corev1.Pod {
	// An archive of files that cannot be compressed is a little larger than they
	// are.
	archiveSize := resource.NewQuantity(spec.SnapshotBytes+spec.SnapshotBytes/64+(64<<20), resource.BinarySI)
	// It only copies files, whatever sandboxes need.
	resources := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("512Mi")}
	mounts := make([]corev1.VolumeMount, 0, 1+len(spec.SubPaths))
	mounts = append(mounts, corev1.VolumeMount{Name: "archive", MountPath: archiveDir})
	for _, subPath := range spec.SubPaths {
		mounts = append(mounts, corev1.VolumeMount{Name: sharedVolume, MountPath: "/" + subPath, SubPath: subPath})
	}
	security := podSecurity()
	security.FSGroupChangePolicy = new(corev1.FSGroupChangeOnRootMismatch) // see addSharedMounts
	pod := &corev1.Pod{
		Name:   spec.Name,
		Labels: map[string]string{LabelRole: RoleJanitor, LabelInstance: c.InstanceID},
		Annotations: map[string]string{
			annotationEpoch:     strconv.FormatInt(spec.Epoch, 10),
			annotationNamespace: spec.Namespace,
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         new(int64(c.ActiveDeadline / time.Second)),
			TerminationGracePeriodSeconds: new(int64(stopSeconds)),
			AutomountServiceAccountToken:  new(false),
			EnableServiceLinks:            new(false),
			SecurityContext:               security,
			Containers: []corev1.Container{{
				Name:    "janitor",
				Image:   c.AgentImage,
				Command: []string{"/hk-agent", "janitor"},
				Env: []corev1.EnvVar{
					{Name: agentapi.EnvListenAddr, Value: ":" + strconv.Itoa(agentPort)},
					{Name: agentapi.EnvPodToken, Value: spec.Token},
					{Name: agentapi.EnvSessionKey, Value: spec.Name},
					{Name: agentapi.EnvEpoch, Value: strconv.FormatInt(spec.Epoch, 10)},
					{Name: agentapi.EnvSessionsDir, Value: sessionsDir},
					{Name: agentapi.EnvArchiveDir, Value: archiveDir},
				},
				Ports:           []corev1.ContainerPort{{Name: "agent", ContainerPort: agentPort}},
				Resources:       corev1.ResourceRequirements{Requests: resources, Limits: resources},
				SecurityContext: containerSecurity(),
				VolumeMounts:    mounts,
			}},
			Volumes: []corev1.Volume{userVolumeSource(spec.Namespace), emptyDir("archive", *archiveSize)},
		},
	}
	if c.RuntimeClassName != "" {
		pod.Spec.RuntimeClassName = &c.RuntimeClassName
	}
	return pod
}
