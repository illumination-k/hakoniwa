//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/runtime/kube"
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
// has the directories of the session, but may write where the session may not, and
// the other way round.
func (s *session) layer1(script string) {
	s.t.Helper()
	s.runPod(
		script,
		corev1.VolumeMount{Name: "shared", MountPath: "/shared/user", SubPath: "user-shared"},
		corev1.VolumeMount{Name: "shared", MountPath: "/shared/session", SubPath: s.sharedSubPath, ReadOnly: true},
	)
}

// inspect runs a script with the directory of the session at /left. It is mounted
// itself, as everywhere else: on the NFS server of these tests, user 1000 gets I/O
// errors when looking it up from the top of the volume.
func (s *session) inspect(script string) {
	s.t.Helper()
	s.runPod(script, corev1.VolumeMount{Name: "shared", MountPath: "/left", SubPath: s.sharedSubPath, ReadOnly: true})
}

// runPod runs a script, which must exit with 0, in a Pod that Hakoniwa knows
// nothing about.
func (s *session) runPod(script string, mounts ...corev1.VolumeMount) {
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
				VolumeMounts:             mounts,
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
	return s.entries(layers, archive.Root)
}

// entries returns what the layers of an archive contain.
func (s *session) entries(layers []io.Reader, root string) []string {
	s.t.Helper()
	dir := s.t.TempDir()
	// Read-only directories would be in the way of the cleanup of TempDir, which
	// runs after this one.
	s.t.Cleanup(func() { makeRemovable(s.t, dir) })
	_, err := archive.ExtractLayers(s.t.Context(), layers, dir, archive.Options{Root: root})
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

// makeRemovable gives the owner access to everything in dir.
func makeRemovable(t *testing.T, dir string) {
	t.Helper()
	// WalkDir reads a directory only after the call for it.
	must(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch entry.Type() {
		case fs.ModeDir:
			return os.Chmod(path, 0o700) //nolint:gosec // a directory
		case 0:
			return os.Chmod(path, 0o600) //nolint:gosec // nobody else uses dir
		default:
			return nil // above all symlinks, which Chmod would follow
		}
	}))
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
// sessions. It can do so even after the session is destroyed, as long as its data
// is retained.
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

	s.call(204, "DELETE", "?retain_seconds=600", nil, nil)
	s.layer1(`[ "$(cat /shared/session/result)" = result ]`)
	// The directory belongs to the incarnation, not to the ID.
	before := s.sharedSubPath
	s.call(204, "DELETE", "?retain_seconds=0", nil, nil)
	s.ensure("created", object{})
	if s.sharedSubPath == before {
		t.Errorf("the next incarnation has the same directory %s", before)
	}
	s.wantOutput("ls -A /shared/session", "")
}

// sweptKey returns the key of the pending record or the snapshot of the session,
// without its suffix.
func (s *session) sweptKey(kind string) string {
	return "_hakoniwa/" + kind + "/" + namespace + "/" + strings.TrimSuffix(strings.TrimPrefix(s.sharedSubPath, "sessions/"), "/shared")
}

// waitSwept waits for a janitor to finish with the session.
func (s *session) waitSwept() {
	s.t.Helper()
	store := openStore(s.t)
	eventually(s.t, "the sweep", 3*time.Minute, func() bool {
		objects, err := store.List(s.t.Context(), s.sweptKey("pending-sweeps"))
		must(s.t, err)
		return len(objects) == 0
	})
}

// sweepAnother returns once a janitor has run for a session destroyed after this
// call, and so has had its chance with all others.
func sweepAnother(t *testing.T) {
	t.Helper()
	s := newSession(t)
	s.ensure("created", object{})
	s.call(204, "DELETE", "?retain_seconds=0", nil, nil)
	s.waitSwept()
}

// W1: what a destroyed session leaves is replaced by a snapshot without secrets.
func TestSharedIsSwept(t *testing.T) {
	needSharedVolume(t)
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", `
		cd /shared/session
		echo result > result; echo SECRET=1 > .env; mkdir .ssh closed; echo key > .ssh/id_rsa
		echo hidden > closed/file; ln -s /etc/passwd link; chmod 0 closed/file closed`)
	s.call(204, "DELETE", "?retain_seconds=0", nil, nil)
	s.waitSwept()

	s.inspect(`left="$(ls -A /left)"; [ -z "$left" ]`)
	store := openStore(t)
	document, err := store.Get(t.Context(), s.sweptKey("shared-snapshots")+".json")
	must(t, err)
	var metadata struct {
		SessionID   string `json:"session_id"`
		ArchivePath string `json:"archive_path"`
		Bytes       int64
	}
	must(t, json.Unmarshal(document, &metadata))
	snapshot, err := store.Get(t.Context(), metadata.ArchivePath)
	must(t, err)
	if got, want := s.entries([]io.Reader{bytes.NewReader(snapshot)}, "shared"), []string{"closed", "closed/file", "link", "result"}; !slices.Equal(got, want) {
		t.Errorf("the snapshot has %q, want %q", got, want)
	}
	info, err := store.Head(t.Context(), metadata.ArchivePath)
	must(t, err)
	if metadata.SessionID != s.id || metadata.Bytes != info.Size {
		t.Errorf("metadata = %s, for %d bytes", document, info.Size)
	}
	// Janitors do not stay.
	eventually(t, "the janitor to go", time.Minute, func() bool {
		pods, err := cluster.CoreV1().Pods(sandboxNamespace).List(t.Context(), metav1.ListOptions{LabelSelector: kube.LabelRole + "=" + kube.RoleJanitor})
		must(t, err)
		return len(pods.Items) == 0
	})
}

// W2: as long as the data of a session is retained, so is its directory.
func TestSharedIsRetained(t *testing.T) {
	needSharedVolume(t)
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", "echo result > /shared/session/result")
	s.call(204, "DELETE", "?retain_seconds=600", nil, nil)
	sweepAnother(t)
	s.inspect(`[ "$(cat /left/result)" = result ]`)
}

// W3: a session that was brought back keeps its directory.
func TestSharedSurvivesReattaching(t *testing.T) {
	needSharedVolume(t)
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", "echo result > /shared/session/result")
	before := s.sharedSubPath
	s.call(204, "DELETE", "", nil, nil)
	s.ensure("reattached", object{"on_destroyed": "reattach"})
	sweepAnother(t)
	s.wantOutput("cat /shared/session/result", "result\n")
	if s.sharedSubPath != before {
		t.Errorf("subPath = %s, before %s", s.sharedSubPath, before)
	}
}
