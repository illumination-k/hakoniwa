//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/illumination-k/hakoniwa"
)

const userVolume = "hk-user-" + namespace

func needUserVolume(t *testing.T) {
	t.Helper()
	if os.Getenv("HAKONIWA_E2E_WORKSPACE_BACKING") != "user_volume" {
		t.Skip("the server does not use workspace_backing: user_volume")
	}
}

func (s *session) subPath() string {
	return "sessions/" + hakoniwa.SessionKey(namespace, s.id)
}

// wantOnUserVolume checks what the workspace of the current Pod is on.
func (s *session) wantOnUserVolume() {
	s.t.Helper()
	pod := s.pod()
	for _, volume := range pod.Spec.Volumes {
		if claim := volume.PersistentVolumeClaim; volume.Name == "workspace" && (claim == nil || claim.ClaimName != userVolume) {
			s.t.Fatalf("workspace = %+v, want the claim %s", volume, userVolume)
		}
	}
	for _, mount := range pod.Spec.Containers[0].VolumeMounts {
		if mount.Name == "workspace" && mount.SubPath != s.subPath() {
			s.t.Fatalf("subPath = %q, want %q", mount.SubPath, s.subPath())
		}
	}
}

// losePod deletes the Pod at once, as if its node had failed.
func (s *session) losePod() {
	s.t.Helper()
	must(s.t, cluster.CoreV1().Pods(sandboxNamespace).Delete(s.t.Context(), s.pod().Name, metav1.DeleteOptions{GracePeriodSeconds: new(int64(0))}))
}

// startProbe starts a Pod that Hakoniwa knows nothing about. It runs a script
// in a directory of a claim.
func startProbe(t *testing.T, claim, subPath, script string) (name string) {
	t.Helper()
	pods := cluster.CoreV1().Pods(sandboxNamespace)
	pod, err := pods.Create(t.Context(), &corev1.Pod{
		GenerateName: "probe-",
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  new(false),
			TerminationGracePeriodSeconds: new(int64(1)),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   new(true),
				RunAsUser:      new(int64(1000)),
				RunAsGroup:     new(int64(1000)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:         "probe",
				Image:        "hakoniwa-sandbox:e2e",
				Command:      []string{"bash", "-ec", script},
				WorkingDir:   "/shared",
				VolumeMounts: []corev1.VolumeMount{{Name: "shared", MountPath: "/shared", SubPath: subPath}},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: new(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
			Volumes: []corev1.Volume{{
				Name:                  "shared",
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}},
		},
	}, metav1.CreateOptions{})
	must(t, err)
	t.Cleanup(func() { _ = pods.Delete(context.Background(), pod.Name, metav1.DeleteOptions{}) })
	return pod.Name
}

// wantSuccess waits for a probe, whose script must have exited with 0.
func wantSuccess(t *testing.T, name string) {
	t.Helper()
	eventually(t, "probe "+name, 3*time.Minute, func() bool {
		pod, err := cluster.CoreV1().Pods(sandboxNamespace).Get(t.Context(), name, metav1.GetOptions{})
		must(t, err)
		if pod.Status.Phase == corev1.PodFailed {
			t.Fatalf("probe %s failed: %+v", name, pod.Status.ContainerStatuses)
		}
		return pod.Status.Phase == corev1.PodSucceeded
	})
}

// E1: a session goes on after its Pod is gone.
func TestUserVolumeResume(t *testing.T) {
	needUserVolume(t)
	s := newSession(t)
	s.ensure("created", object{})
	s.wantOnUserVolume()
	s.run("", "mkdir dir; echo saved > dir/file; ln -s dir/file link")
	s.checkpoint(1, false)
	before := s.pod()
	s.losePod()
	s.wantSuspended("pod_lost", true)
	s.ensure("resumed", object{})
	s.wantOnUserVolume()
	if s.pod().UID == before.UID {
		t.Error("the pod is the same")
	}
	s.wantOutput("cat link; find . -mindepth 1 | sort", "saved\n./dir\n./dir/file\n./link\n")
}

// E2: a restore leaves nothing but the generation, although the directory still
// has what was written after it.
func TestUserVolumeRestoreIsExact(t *testing.T) {
	needUserVolume(t)
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", "echo a > a")
	s.checkpoint(1, false)
	s.run("", "echo changed > a; mkdir -p dir; echo b > dir/b")
	s.losePod()
	s.wantSuspended("pod_lost", false)
	s.wantError(409, "rollback_required", "PUT", "", object{})
	// Otherwise this would pass without the restore removing anything.
	wantSuccess(t, startProbe(t, userVolume, s.subPath(), `[ "$(cat dir/b)" = b ]`))

	s.call(200, "POST", "/restore", object{"gen": 1}, nil)
	s.wantOutput("cat a; ls -A", "a\na\n")

	// Generation 0 has no archive, so the agent is not told to restore anything.
	s.call(200, "POST", "/restore", object{"gen": 0, "keep_current": false}, nil)
	s.wantOutput("ls -A", "")
}

// An ID that is used again after its session was destroyed for good has the same
// directory.
func TestUserVolumeNewSessionIsEmpty(t *testing.T) {
	needUserVolume(t)
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", "echo old > file")
	s.call(204, "DELETE", "?retain_seconds=0", nil, nil)
	s.ensure("created", object{})
	s.wantOutput("ls -A", "")
}

// E3: sessions of a namespace have a volume in common, but not their files.
func TestUserVolumeSessionsAreSeparate(t *testing.T) {
	needUserVolume(t)
	first, second := newSession(t), newSession(t)
	for _, s := range []*session{first, second} {
		s.ensure("created", object{})
		s.wantOnUserVolume()
	}
	first.run("", "echo 1 > first")
	second.run("", "echo 2 > second")
	first.wantOutput("ls -A", "first\n")
	second.wantOutput("ls -A", "second\n")
	// The directories are next to each other, but there is no way up.
	first.wantOutput("ls -d ../sessions ../"+hakoniwa.SessionKey(namespace, second.id)+" 2>/dev/null | wc -l", "0\n")
}

// E4: two Pods can have the same directory mounted and see what the other one
// writes. This is about the storage: Hakoniwa has no part in it.
func TestSharedSubPath(t *testing.T) {
	needUserVolume(t)
	claims := cluster.CoreV1().PersistentVolumeClaims(sandboxNamespace)
	claim, err := claims.Create(t.Context(), &corev1.PersistentVolumeClaim{
		GenerateName: "probe-",
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			StorageClassName: new(os.Getenv("HAKONIWA_E2E_STORAGE_CLASS")),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")},
			},
		},
	}, metav1.CreateOptions{})
	must(t, err)
	t.Cleanup(func() { _ = claims.Delete(context.Background(), claim.Name, metav1.DeleteOptions{}) })

	// Each answers what the other one wrote, so neither can end before both
	// run at the same time.
	script := func(own, other string) string {
		return fmt.Sprintf(`
			await() { until [ "$(cat "$1" 2>/dev/null)" = "$2" ]; do sleep 0.2; done; }
			echo hello > from-%[1]s
			await from-%[2]s hello
			echo "%[1]s read it" > answer-%[1]s
			await answer-%[2]s "%[2]s read it"`, own, other)
	}
	a := startProbe(t, claim.Name, "sessions/shared", script("a", "b"))
	b := startProbe(t, claim.Name, "sessions/shared", script("b", "a"))
	wantSuccess(t, a)
	wantSuccess(t, b)
}
