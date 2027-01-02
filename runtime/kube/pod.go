package kube

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// Labels of a sandbox Pod. There are no others.
const (
	// LabelSessionKey has a hakoniwa.SessionKey; the session ID itself appears
	// nowhere in a Pod.
	LabelSessionKey = "hakoniwa.io/session-key"
	// LabelInstance has Config.InstanceID.
	LabelInstance = "hakoniwa.io/instance"
)

const (
	annotationEpoch     = "hakoniwa.io/epoch"
	annotationNamespace = "hakoniwa.io/namespace"

	agentPort = 7071
	// userID is who commands run as. Images need not know this user.
	userID = 1000

	workspaceDir = "/workspace"
	tmpDir       = "/tmp"
	agentDir     = "/hk/bin"
	archiveDir   = "/hk/archive"

	// stopSeconds is short because the agent ends at once and nothing in a Pod
	// is worth waiting for.
	stopSeconds = 5
)

func (c Config) pod(spec hakoniwa.SandboxSpec) *corev1.Pod {
	pod := &corev1.Pod{
		Name:   hakoniwa.PodName(spec.SessionKey, spec.Epoch),
		Labels: map[string]string{LabelSessionKey: spec.SessionKey, LabelInstance: c.InstanceID},
		Annotations: map[string]string{
			annotationEpoch:     strconv.FormatInt(spec.Epoch, 10),
			annotationNamespace: spec.Namespace,
		},
		Spec: corev1.PodSpec{
			// A restarted agent would have forgotten which commands it ran.
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         new(int64(c.ActiveDeadline / time.Second)),
			TerminationGracePeriodSeconds: new(int64(stopSeconds)),
			AutomountServiceAccountToken:  new(false),
			EnableServiceLinks:            new(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   new(true),
				RunAsUser:      new(int64(userID)),
				RunAsGroup:     new(int64(userID)),
				FSGroup:        new(int64(userID)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			InitContainers: []corev1.Container{{
				Name:            "install-agent",
				Image:           c.AgentImage,
				Command:         []string{"/hk-agent", "install", agentDir + "/hk-agent"},
				Resources:       c.resources(),
				SecurityContext: containerSecurity(),
				VolumeMounts:    []corev1.VolumeMount{{Name: "agent", MountPath: agentDir}},
			}},
			Containers: []corev1.Container{{
				Name:            "sandbox",
				Image:           c.Image,
				Command:         []string{agentDir + "/hk-agent"},
				Env:             environment(spec),
				Ports:           []corev1.ContainerPort{{Name: "agent", ContainerPort: agentPort}},
				Resources:       c.resources(),
				SecurityContext: containerSecurity(),
				VolumeMounts: []corev1.VolumeMount{
					{Name: "agent", MountPath: agentDir, ReadOnly: true},
					{Name: "workspace", MountPath: workspaceDir},
					{Name: "tmp", MountPath: tmpDir},
					{Name: "archive", MountPath: archiveDir},
				},
			}},
			Volumes: []corev1.Volume{
				emptyDir("agent", resource.MustParse("64Mi")),
				emptyDir("workspace", c.WorkspaceSize),
				emptyDir("tmp", c.TmpSize),
				emptyDir("archive", c.ArchiveSize),
			},
		},
	}
	if c.RuntimeClassName != "" {
		pod.Spec.RuntimeClassName = &c.RuntimeClassName
	}
	if c.WorkspaceBacking == BackingUserVolume {
		useUserVolume(pod, spec)
	}
	return pod
}

func (c Config) resources() corev1.ResourceRequirements {
	list := corev1.ResourceList{corev1.ResourceCPU: c.CPU, corev1.ResourceMemory: c.Memory}
	return corev1.ResourceRequirements{Requests: list, Limits: list}
}

// containerSecurity makes writes outside the volumes fail instead of getting
// lost with the Pod.
func containerSecurity() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func emptyDir(name string, size resource.Quantity) corev1.Volume {
	return corev1.Volume{Name: name, EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &size}}
}

// environment puts the variables of the agent last, where they win.
func environment(spec hakoniwa.SandboxSpec) []corev1.EnvVar {
	// The home directory is in the workspace, as nothing else is both writable
	// and saved.
	variables := map[string]string{"HOME": workspaceDir}
	maps.Copy(variables, spec.Env)
	env := make([]corev1.EnvVar, 0, len(variables)+7)
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		// Kubernetes expands $(NAME), and $$ is a literal $.
		env = append(env, corev1.EnvVar{Name: name, Value: strings.ReplaceAll(variables[name], "$", "$$")})
	}
	return append(
		env,
		corev1.EnvVar{Name: agentapi.EnvListenAddr, Value: ":" + strconv.Itoa(agentPort)},
		corev1.EnvVar{Name: agentapi.EnvPodToken, Value: spec.Token},
		corev1.EnvVar{Name: agentapi.EnvSessionKey, Value: spec.SessionKey},
		corev1.EnvVar{Name: agentapi.EnvEpoch, Value: strconv.FormatInt(spec.Epoch, 10)},
		corev1.EnvVar{Name: agentapi.EnvWorkspaceDir, Value: workspaceDir},
		corev1.EnvVar{Name: agentapi.EnvTmpDir, Value: tmpDir},
		corev1.EnvVar{Name: agentapi.EnvArchiveDir, Value: archiveDir},
	)
}
