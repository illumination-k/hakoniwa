// Package kube runs sandboxes as plain Pods.
package kube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
	"github.com/illumination-k/hakoniwa/runtime/agentboot"
)

// Config describes the Pods. Fields other than the images, the namespace and the
// instance have defaults.
type Config struct {
	// Namespace is the Kubernetes namespace of the Pods. It must not be shared
	// with another installation of Hakoniwa, as names could collide.
	Namespace string
	// InstanceID identifies the installation and must stay the same. Pods with
	// another one are ignored, so that mixing up installations or state stores
	// does not delete them. It has to be valid as the value of a label.
	InstanceID string
	// Image is what commands run in. It needs nothing of Hakoniwa, but CA
	// certificates if the object storage is reached over HTTPS.
	Image string
	// AgentImage provides hk-agent at /hk-agent.
	AgentImage string
	// RuntimeClassName selects the isolation, such as Kata Containers. If it is
	// empty, Pods get the default runtime of the cluster, which usually shares
	// the kernel of the node.
	RuntimeClassName string
	// CPU (2) and Memory (4Gi) are both requested and the limit: Kata sizes the
	// VM by the limit.
	CPU    resource.Quantity
	Memory resource.Quantity
	// WorkspaceSize (20Gi), TmpSize (1Gi) and ArchiveSize (20Gi) limit the
	// volumes. Kubernetes evicts a Pod that exceeds them. An archive can be as
	// large as Limits.WorkspaceBytes.
	WorkspaceSize resource.Quantity
	TmpSize       resource.Quantity
	ArchiveSize   resource.Quantity
	// SharedVolume adds /shared/user and /shared/session to the sandboxes. They
	// are on one ReadWriteMany volume per Hakoniwa namespace and not part of
	// checkpoints; the workspace stays on its own volume.
	SharedVolume bool
	// UserVolumeStorageClass and UserVolumeSize (100Gi) describe the volumes of
	// SharedVolume. The class is required then and must support ReadWriteMany.
	// The size is for all sessions of a Hakoniwa namespace together.
	UserVolumeStorageClass string
	UserVolumeSize         resource.Quantity
	// ActiveDeadline (25h) is when Kubernetes stops a Pod even if nobody else
	// does.
	ActiveDeadline time.Duration
}

func (c Config) withDefaults() Config {
	for _, field := range []struct {
		quantity *resource.Quantity
		value    string
	}{
		{&c.CPU, "2"},
		{&c.Memory, "4Gi"},
		{&c.WorkspaceSize, "20Gi"},
		{&c.TmpSize, "1Gi"},
		{&c.ArchiveSize, "20Gi"},
		{&c.UserVolumeSize, "100Gi"},
	} {
		if field.quantity.IsZero() {
			*field.quantity = resource.MustParse(field.value)
		}
	}
	if c.ActiveDeadline == 0 {
		c.ActiveDeadline = 25 * time.Hour
	}
	return c
}

const (
	pollInterval = 250 * time.Millisecond
	// probeTimeout limits one attempt to reach the agent.
	probeTimeout = 2 * time.Second
	dialTimeout  = 5 * time.Second
)

// Runtime is a hakoniwa.Runtime on Kubernetes. It needs permission to create,
// get, list and delete Pods in Config.Namespace, and with Config.SharedVolume to
// create and get PersistentVolumeClaims.
type Runtime struct {
	config Config
	pods   typedcorev1.PodInterface
	claims typedcorev1.PersistentVolumeClaimInterface
	client *http.Client
	port   int // always agentPort except in tests
}

var _ hakoniwa.Runtime = (*Runtime)(nil)

// New returns a Runtime. It does not contact the cluster.
func New(client kubernetes.Interface, config Config) (*Runtime, error) {
	if config.Namespace == "" || config.Image == "" || config.AgentImage == "" || config.InstanceID == "" {
		return nil, errors.New("kube: Namespace, Image, AgentImage and InstanceID are required")
	}
	if problems := content.IsLabelValue(config.InstanceID); len(problems) > 0 {
		return nil, fmt.Errorf("kube: instance ID %q: %s", config.InstanceID, strings.Join(problems, ", "))
	}
	if config.ActiveDeadline < 0 || config.ActiveDeadline%time.Second != 0 {
		return nil, fmt.Errorf("kube: active deadline of %s", config.ActiveDeadline)
	}
	if config.SharedVolume && config.UserVolumeStorageClass == "" {
		return nil, errors.New("kube: the shared volume needs a storage class")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck,forcetypeassert // documented type
	// Pods are reached directly, whatever proxy the environment names.
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: dialTimeout}).DialContext
	return &Runtime{
		config: config.withDefaults(),
		pods:   client.CoreV1().Pods(config.Namespace),
		claims: client.CoreV1().PersistentVolumeClaims(config.Namespace),
		client: &http.Client{Transport: transport},
		port:   agentPort,
	}, nil
}

// CreateSandbox implements hakoniwa.Runtime. It waits until ctx ends. After a
// failure the Pod may exist; ListSandboxes finds it.
func (r *Runtime) CreateSandbox(ctx context.Context, spec hakoniwa.SandboxSpec) (*hakoniwa.SandboxRef, error) {
	if r.config.SharedVolume {
		if spec.Incarnation == "" {
			return nil, errors.New("kube: the shared volume needs the incarnation")
		}
		if err := r.ensureUserVolume(ctx, spec.Namespace); err != nil {
			return nil, err
		}
	}
	// An existing Pod of that name is not taken over: epochs are used once, so
	// it is not what the caller thinks it is.
	pod, err := r.pods.Create(ctx, r.config.pod(spec), metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("kube: create pod: %w", err)
	}
	return r.waitReady(ctx, pod, agentapi.Credentials{Token: spec.Token, SessionKey: spec.SessionKey, Epoch: spec.Epoch})
}

// waitReady returns once the agent in a new Pod answers.
func (r *Runtime) waitReady(ctx context.Context, pod *corev1.Pod, credentials agentapi.Credentials) (*hakoniwa.SandboxRef, error) {
	name, uid := pod.Name, pod.UID
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	status := "just created"
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("kube: pod %s is not ready (%s): %w", name, status, ctx.Err())
		case <-ticker.C:
		}
		pod, err := r.pods.Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err) || err == nil && pod.UID != uid:
			return nil, fmt.Errorf("kube: pod %s was deleted while starting", name)
		case err != nil:
			status = err.Error()
			continue
		case stopped(pod):
			return nil, fmt.Errorf("kube: pod %s stopped while starting (%s)", name, describe(pod))
		}
		status = describe(pod)
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
			continue
		}
		ref, err := newRef(pod)
		if err != nil {
			return nil, err
		}
		if err := r.probe(ctx, ref, credentials); err != nil {
			status += ", agent does not answer: " + err.Error()
			continue
		}
		return ref, nil
	}
}

// probe returns nil if the agent of this very Pod answers and accepts the
// credentials.
func (r *Runtime) probe(ctx context.Context, ref *hakoniwa.SandboxRef, credentials agentapi.Credentials) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	signed := *ref
	signed.SessionKey = credentials.SessionKey // a janitor has its name there, which its ref lacks
	return agentboot.Probe(ctx, r, &signed, credentials.Token)
}

// DeleteSandbox implements hakoniwa.Runtime. It does not wait for the end of
// the Pod.
func (r *Runtime) DeleteSandbox(ctx context.Context, ref *hakoniwa.SandboxRef) error {
	err := r.pods.Delete(ctx, ref.Name, metav1.DeleteOptions{
		Preconditions: metav1.NewUIDPreconditions(ref.UID),
	})
	// A conflict means that the name belongs to another Pod by now.
	if err == nil || apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return fmt.Errorf("kube: delete pod: %w", err)
}

// ListSandboxes implements hakoniwa.Runtime. It leaves out the Pods of other
// instances.
func (r *Runtime) ListSandboxes(ctx context.Context) ([]*hakoniwa.SandboxRef, error) {
	pods, err := r.pods.List(ctx, metav1.ListOptions{LabelSelector: LabelSessionKey + "," + LabelInstance + "=" + r.config.InstanceID})
	if err != nil {
		return nil, fmt.Errorf("kube: list pods: %w", err)
	}
	return newRefs(pods), nil
}

func newRefs(pods *corev1.PodList) []*hakoniwa.SandboxRef {
	refs := make([]*hakoniwa.SandboxRef, 0, len(pods.Items))
	for i := range pods.Items {
		ref, err := newRef(&pods.Items[i])
		if err != nil {
			slog.Warn("ignore pod", "error", err)
			continue
		}
		refs = append(refs, ref)
	}
	return refs
}

// AgentClient implements hakoniwa.Runtime by connecting to the Pod IP.
func (r *Runtime) AgentClient(ref *hakoniwa.SandboxRef) (client *http.Client, baseURL string, err error) {
	if ref.Address == "" {
		return nil, "", fmt.Errorf("kube: pod %s has no address", ref.Name)
	}
	return r.client, "http://" + net.JoinHostPort(ref.Address, strconv.Itoa(r.port)), nil
}

func newRef(pod *corev1.Pod) (*hakoniwa.SandboxRef, error) {
	epoch, err := strconv.ParseInt(pod.Annotations[annotationEpoch], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("kube: pod %s: annotation %s: %w", pod.Name, annotationEpoch, err)
	}
	return &hakoniwa.SandboxRef{
		Namespace:  pod.Annotations[annotationNamespace],
		SessionKey: pod.Labels[LabelSessionKey],
		Epoch:      epoch,
		Name:       pod.Name,
		UID:        string(pod.UID),
		Address:    pod.Status.PodIP,
		CreatedAt:  pod.CreationTimestamp.UTC(),
		Stopped:    stopped(pod),

		SharedSubPath: sharedSubPath(pod),
	}, nil
}

// stopped tells whether a Pod is over or about to be. Its containers never
// restart.
func stopped(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
}

// describe tells why a Pod is not ready.
func describe(pod *corev1.Pod) string {
	parts := []string{"phase " + string(pod.Status.Phase)}
	if pod.Status.Reason != "" {
		parts = append(parts, pod.Status.Reason)
	}
	for i := range pod.Status.Conditions {
		if c := &pod.Status.Conditions[i]; c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			parts = append(parts, c.Reason+": "+c.Message)
		}
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for i := range statuses {
			switch state := &statuses[i].State; {
			case state.Waiting != nil:
				parts = append(parts, fmt.Sprintf("container %s waits: %s", statuses[i].Name, state.Waiting.Reason))
			case state.Terminated != nil && state.Terminated.ExitCode != 0:
				parts = append(parts, fmt.Sprintf("container %s exited with %d: %s", statuses[i].Name, state.Terminated.ExitCode, state.Terminated.Reason))
			}
		}
	}
	return strings.Join(parts, ", ")
}
