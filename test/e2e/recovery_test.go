//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/objectstore/s3"
)

const (
	serverNamespace  = "hakoniwa-system"
	serverDeployment = "deployment/hakoniwa-server"
)

func eventually(t *testing.T, what string, timeout time.Duration, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); !done(); time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// readyServer returns the server Pod if there is exactly one and it leads.
func readyServer(t *testing.T) *corev1.Pod {
	t.Helper()
	pods, err := cluster.CoreV1().Pods(serverNamespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/name=hakoniwa-server",
	})
	must(t, err)
	if len(pods.Items) != 1 || pods.Items[0].DeletionTimestamp != nil {
		return nil
	}
	for _, condition := range pods.Items[0].Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return &pods.Items[0]
		}
	}
	return nil
}

// replaceServer runs kubectl in the namespace of the server, which must lead
// to another server Pod, and connects to that one. It is also used for
// cleaning up, when the context of the test has ended.
func replaceServer(t *testing.T, args ...string) {
	t.Helper()
	before := readyServer(t)
	if before == nil {
		t.Fatal("the server is not ready")
	}
	cmd := exec.CommandContext(context.Background(), "kubectl", append([]string{"-n", serverNamespace}, args...)...) //nolint:gosec // only called with constants
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kubectl %v: %v: %s", args, err, output)
	}
	eventually(t, "the next server", 3*time.Minute, func() bool {
		pod := readyServer(t)
		return pod != nil && pod.UID != before.UID
	})
	must(t, connect())
}

// wantSuspended waits for the session to be suspended and checks how calls are
// refused.
func (s *session) wantSuspended(reason string, clean bool) {
	s.t.Helper()
	eventually(s.t, "the session to be suspended", 2*time.Minute, func() bool {
		var got struct{ State string }
		s.call(200, "GET", "", nil, &got)
		return got.State == "SUSPENDED"
	})
	details := s.wantError(409, "session_suspended", "POST", "/exec", object{"command": []string{"true"}})
	if details["reason"] != reason || details["clean"] != clean {
		s.t.Fatalf("details = %v, want reason %s, clean %t", details, reason, clean)
	}
}

// openStore gives access to the storage itself, with the credentials from run.sh.
func openStore(t *testing.T) *s3.Store {
	t.Helper()
	store, err := s3.New(t.Context(), s3.Config{
		Bucket:       "hakoniwa",
		Region:       "us-east-1",
		Endpoint:     os.Getenv("HAKONIWA_E2E_S3_ENDPOINT"),
		UsePathStyle: true,
	})
	must(t, err)
	return store
}

func TestDestroyDeletesEverything(t *testing.T) {
	store := openStore(t)
	s := newSession(t)
	objects := func() int {
		t.Helper()
		found, err := store.List(t.Context(), hakoniwa.SessionPrefix(namespace, s.id))
		must(t, err)
		return len(found)
	}
	s.ensure("created", object{})
	s.run("", "echo one > file")
	s.checkpoint(1, false)
	if got := objects(); got < 3 { // state, manifest and archive
		t.Fatalf("%d objects before destroying, want at least 3", got)
	}
	s.call(204, "DELETE", "?retain_seconds=0", nil, nil)
	if got := objects(); got != 0 {
		t.Errorf("%d objects are left", got)
	}
	s.wantError(404, "session_not_found", "GET", "", nil)
}

func TestIdleSessionIsSuspended(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{"idle_timeout_seconds": 5})
	s.run("", "echo unsaved > file")
	s.wantSuspended("idle", true)
	s.ensure("resumed", object{"idle_timeout_seconds": 1800})
	s.wantOutput("cat file", "unsaved\n")
}

func TestLostPodNeedsRestore(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", "echo saved > file")
	s.checkpoint(1, false)
	s.run("", "echo unsaved > file")
	must(t, cluster.CoreV1().Pods(sandboxNamespace).Delete(t.Context(), s.pod().Name, metav1.DeleteOptions{GracePeriodSeconds: new(int64(0))}))
	s.wantSuspended("pod_lost", false)
	details := s.wantError(409, "rollback_required", "PUT", "", object{})
	if details["clean"] != false || details["head_gen"] != 1.0 {
		t.Errorf("details = %v", details)
	}
	s.call(200, "POST", "/restore", object{"gen": "head"}, nil)
	s.wantOutput("cat file", "saved\n")
}

func TestExecSurvivesServer(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{})
	before := s.pod()
	// Long enough to be running still when the next server takes over, which
	// has to wait for the Lease to expire.
	command := object{
		"exec_id": "long", "wait_seconds": 1,
		"command": []string{"bash", "-c", "echo ran >> log; sleep 60; echo done"},
	}
	s.call(202, "POST", "/exec", command, nil)
	replaceServer(t, "delete", "pod", "-l", "app.kubernetes.io/name=hakoniwa-server", "--force", "--grace-period=0")

	type result struct {
		Status string
		Stdout []byte
	}
	var got result
	s.call(200, "GET", "/execs/long", nil, &got)
	t.Logf("status after the restart: %s", got.Status)
	eventually(t, "the command to end", 2*time.Minute, func() bool {
		s.call(200, "GET", "/execs/long", nil, &got)
		return got.Status != "running"
	})
	if got.Status != "completed" || string(got.Stdout) != "done\n" {
		t.Errorf("result = %s, %q", got.Status, got.Stdout)
	}
	// Repeating the request returns the same result instead of running again.
	command["wait_seconds"] = 60
	got = result{}
	s.call(200, "POST", "/exec", command, &got)
	if string(got.Stdout) != "done\n" {
		t.Errorf("repeated: %s, %q", got.Status, got.Stdout)
	}
	s.wantOutput("cat log", "ran\n")
	if after := s.pod(); after.UID != before.UID {
		t.Error("the pod was replaced")
	}
}

func TestSandboxLimit(t *testing.T) {
	existing, refused := newSession(t), newSession(t)
	existing.ensure("created", object{})
	existing.run("", "echo kept > file")
	// Sessions are cleaned up after this, with the limit gone.
	t.Cleanup(func() { replaceServer(t, "set", "env", serverDeployment, "HAKONIWA_MAX_SANDBOXES-") })
	replaceServer(t, "set", "env", serverDeployment, "HAKONIWA_MAX_SANDBOXES=1")

	refused.wantError(429, "quota_exceeded", "PUT", "", object{})
	refused.wantError(404, "session_not_found", "GET", "", nil)
	existing.ensure("unchanged", object{})
	existing.wantOutput("cat file", "kept\n")
	existing.call(204, "DELETE", "?retain_seconds=0", nil, nil)
	refused.ensure("created", object{})
}
