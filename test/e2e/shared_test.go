//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

func needSharedVolume(t *testing.T) {
	t.Helper()
	if os.Getenv("HAKONIWA_E2E_SHARED_VOLUME") != "true" {
		t.Skip("the server does not use shared_volume")
	}
}

// losePod deletes the Pod at once, as if its node had failed.
func (s *session) losePod() {
	s.t.Helper()
	must(s.t, cluster.CoreV1().Pods(sandboxNamespace).Delete(s.t.Context(), s.pod().Name, metav1.DeleteOptions{GracePeriodSeconds: new(int64(0))}))
}

// layer1 runs a script in the role of the program that the sessions work for. It
// is not a part of Hakoniwa, so this is a Pod that Hakoniwa knows nothing about.
// It has the directories of the session, but may write where the session may not,
// and the other way round. The script must exit with 0.
func (s *session) layer1(script string) {
	s.t.Helper()
	pods := cluster.CoreV1().Pods(sandboxNamespace)
	pod, err := pods.Create(s.t.Context(), &corev1.Pod{
		GenerateName: "layer1-",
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
				Name:                     "layer1",
				Image:                    "hakoniwa-sandbox:e2e",
				Command:                  []string{"bash", "-exc", script},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				VolumeMounts: []corev1.VolumeMount{
					{Name: "shared", MountPath: "/shared/user", SubPath: "user-shared"},
					{Name: "shared", MountPath: "/shared/session", SubPath: "sessions/" + hakoniwa.SessionKey(namespace, s.id) + "/shared", ReadOnly: true},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: new(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
			Volumes: []corev1.Volume{{
				Name:                  "shared",
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "hk-user-" + namespace},
			}},
		},
	}, metav1.CreateOptions{})
	must(s.t, err)
	s.t.Cleanup(func() { _ = pods.Delete(context.Background(), pod.Name, metav1.DeleteOptions{}) })
	eventually(s.t, pod.Name, 3*time.Minute, func() bool {
		pod, err = pods.Get(s.t.Context(), pod.Name, metav1.GetOptions{})
		must(s.t, err)
		if pod.Status.Phase == corev1.PodFailed {
			s.t.Fatalf("%s failed: %+v", pod.Name, pod.Status.ContainerStatuses)
		}
		return pod.Status.Phase == corev1.PodSucceeded
	})
}

// archived returns what a generation in object storage contains.
func (s *session) archived(gen int64) []string {
	s.t.Helper()
	store := openStore(s.t)
	manifests, err := objstate.New(store).ListGenerations(s.t.Context(), namespace, s.id)
	must(s.t, err)
	i := slices.IndexFunc(manifests, func(m *hakoniwa.Manifest) bool { return m.Gen == gen })
	if i < 0 {
		s.t.Fatalf("there is no generation %d", gen)
	}
	layers := make([]io.Reader, 0, len(manifests[i].Layers))
	for _, layer := range manifests[i].Layers {
		var content bytes.Buffer
		for _, chunk := range layer.Chunks {
			part, err := store.Get(s.t.Context(), hakoniwa.SessionPrefix(namespace, s.id)+chunk.Path)
			must(s.t, err)
			content.Write(part)
		}
		layers = append(layers, &content)
	}
	dir := s.t.TempDir()
	_, err = archive.ExtractLayers(s.t.Context(), layers, dir, archive.Options{})
	must(s.t, err)
	var entries []string
	// This does not follow symlinks.
	must(s.t, filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		entries = append(entries, rel)
		return err
	}))
	return entries
}

// S1: /shared/session outlives the Pod, and the workspace still does not.
func TestSharedOutlivesThePod(t *testing.T) {
	needSharedVolume(t)
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", "echo saved > saved; echo 1 > /shared/session/before")
	s.checkpoint(1, false)
	s.run("", "echo unsaved > unsaved; echo 2 > /shared/session/after")
	before := s.pod()
	s.losePod()
	s.wantSuspended("pod_lost", false)
	s.wantError(409, "rollback_required", "PUT", "", object{})
	s.call(200, "POST", "/restore", object{"gen": "head"}, nil)
	if s.pod().UID == before.UID {
		t.Error("the pod is the same")
	}
	s.wantOutput("cd /shared/session; cat before after", "1\n2\n")
	s.wantOutput("ls -A", "saved\n")
}

// S2: checkpoints have nothing of /shared, and going back to one changes nothing
// there.
func TestSharedIsNotInCheckpoints(t *testing.T) {
	needSharedVolume(t)
	s := newSession(t)
	s.ensure("created", object{})
	// The link is the only way from the workspace to there. It is saved as a link.
	s.run("", "echo a > file; ln -s /shared/session link; mkdir link/dir; echo 1 > link/dir/shared")
	s.checkpoint(1, false)
	if got := s.archived(1); !slices.Equal(got, []string{"file", "link"}) {
		t.Errorf("the archive has %q, want file and link", got)
	}
	s.run("", "echo 2 >> link/dir/shared; echo 3 > link/new")
	s.checkpoint(1, true)

	const list = `cd /shared/session; find . -printf '%P %y %m %T@\n' | sort; cat dir/shared new`
	want := s.run("", list)
	s.checkpoint(1, true)
	s.losePod()
	s.wantSuspended("pod_lost", true)
	s.ensure("resumed", object{})
	s.wantOutput(list, want)

	s.run("", "rm link; echo b > file")
	s.checkpoint(2, false)
	for _, gen := range []int{1, 0} {
		s.call(200, "POST", "/restore", object{"gen": gen}, nil)
		s.wantOutput(list, want)
	}
	s.wantOutput("ls -A", "")
}

// S3: layer 1 writes to /shared/user, and sessions can only read it. They have
// nothing of each other.
func TestSharedPermissions(t *testing.T) {
	needSharedVolume(t)
	s, other := newSession(t), newSession(t)
	s.ensure("created", object{})
	other.ensure("created", object{})
	file := "/shared/user/" + s.id
	s.layer1("echo instructions > " + file)
	for _, session := range []*session{s, other} {
		session.wantOutput("cat "+file, "instructions\n")
	}
	// Each has to fail because of the mount, not because of who owns the file:
	// layer 1 has the same user.
	s.wantOutput(`
		for command in "touch /shared/user/new" "mkdir /shared/user/new" "echo x >> `+file+`" "chmod 777 `+file+`" "rm -f `+file+`"; do
			if output="$(bash -c "$command" 2>&1)"; then
				echo "$command worked"
			elif [[ "$output" != *"Read-only file system"* ]]; then
				echo "$command: $output"
			fi
		done`, "")
	s.wantOutput("cat "+file, "instructions\n")

	s.run("", "echo private > /shared/session/file")
	other.wantOutput("ls -A /shared/session; ls -A /shared", "session\nuser\n")
}

// S4: layer 1 picks up what a session left for it and publishes it to all
// sessions. It can do so even after the session is destroyed.
func TestSharedPromotion(t *testing.T) {
	needSharedVolume(t)
	s, other := newSession(t), newSession(t)
	s.ensure("created", object{})
	other.ensure("created", object{})
	s.run("", "echo result > /shared/session/result")
	s.layer1(`
		[ "$(cat /shared/session/result)" = result ]
		output="$(touch /shared/session/new 2>&1)" && exit 1
		[[ "$output" == *"Read-only file system"* ]]
		cp -P /shared/session/result /shared/user/` + s.id)
	other.wantOutput("cat /shared/user/"+s.id, "result\n")

	s.call(204, "DELETE", "?retain_seconds=0", nil, nil)
	s.layer1(`[ "$(cat /shared/session/result)" = result ]`)
	// The directory belongs to the ID, not to the incarnation.
	s.ensure("created", object{})
	s.wantOutput("ls -A; cat /shared/session/result", "result\n")
}
