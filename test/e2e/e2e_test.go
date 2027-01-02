//go:build e2e

// Package e2e tests a server that run.sh deployed into the current cluster.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/runtime/kube"
)

const (
	namespace        = "e2e" // of the API key
	sandboxNamespace = "hakoniwa-sandboxes"
)

var (
	serverURL  string
	disconnect func()
	cluster    kubernetes.Interface
)

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), nil,
	).ClientConfig()
	if err != nil {
		return 0, err
	}
	if cluster, err = kubernetes.NewForConfig(config); err != nil {
		return 0, err
	}
	if err = connect(); err != nil {
		return 0, err
	}
	defer func() { disconnect() }()
	return m.Run(), nil
}

// connect sets serverURL to the current server Pod. Forwarding does not
// follow when that is replaced.
func connect() (err error) {
	if disconnect != nil {
		disconnect()
	}
	serverURL, disconnect, err = forward()
	return err
}

var forwarding = regexp.MustCompile(`Forwarding from (127\.0\.0\.1:\d+) `)

// forward makes the server reachable and returns its URL and a stop
// function. kubectl writes to a file, not to this process's output: a
// child that inherits the test binary's stdout or stderr keeps `go test`
// waiting for I/O long after the tests have passed. stop kills kubectl
// and waits for it, so nothing outlives the test binary.
func forward() (string, func(), error) {
	log, err := os.CreateTemp("", "hakoniwa-port-forward-*.log")
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", "port-forward", "-n", "hakoniwa-system", "service/hakoniwa-server", ":8080") //nolint:gosec // arguments are constants
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		cancel()
		_ = log.Close()
		return "", nil, err
	}
	stop := func() {
		cancel()
		_ = cmd.Wait()
		_ = log.Close()
		_ = os.Remove(log.Name())
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		content, err := os.ReadFile(log.Name())
		if err == nil {
			if match := forwarding.FindSubmatch(content); match != nil {
				return "http://" + string(match[1]), stop, nil
			}
		}
		if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	stop()
	return "", nil, fmt.Errorf("kubectl port-forward did not start; see %s", log.Name())
}

// session is a session of the test, destroyed at its end.
type session struct {
	t  *testing.T
	id string
	// sharedSubPath is that of the last ensure. It is empty without shared_volume.
	sharedSubPath string
}

func newSession(t *testing.T) *session {
	t.Helper()
	s := &session{t: t, id: fmt.Sprintf("Raw-Id-%d", time.Now().UnixNano())}
	t.Cleanup(func() {
		// The context of the test has ended by now.
		if status, body := s.request(context.Background(), "HAKONIWA_E2E_API_KEY", "DELETE", "?retain_seconds=0", nil); status != 204 && status != 404 {
			t.Errorf("clean up: %d %s", status, body)
		}
	})
	return s
}

type object = map[string]any

func (s *session) request(ctx context.Context, keyVariable, method, path string, body any) (int, []byte) {
	s.t.Helper()
	encoded, err := json.Marshal(body)
	must(s.t, err)
	req, err := http.NewRequestWithContext(ctx, method, serverURL+"/v1/sessions/"+s.id+path, bytes.NewReader(encoded))
	must(s.t, err)
	req.Header.Set("Authorization", "Bearer "+os.Getenv(keyVariable))
	resp, err := http.DefaultClient.Do(req)
	must(s.t, err)
	defer func() { _ = resp.Body.Close() }()
	content, err := io.ReadAll(resp.Body)
	must(s.t, err)
	return resp.StatusCode, content
}

// call expects status and decodes the response into out unless that is nil.
func (s *session) call(status int, method, path string, body, out any) {
	s.t.Helper()
	got, content := s.request(s.t.Context(), "HAKONIWA_E2E_API_KEY", method, path, body)
	if got != status {
		s.t.Fatalf("%s %s: status %d, want %d: %s", method, path, got, status, content)
	}
	if out != nil {
		must(s.t, json.Unmarshal(content, out))
	}
}

// wantError returns the details of the error.
func (s *session) wantError(status int, code, method, path string, body any) object {
	s.t.Helper()
	var failure struct {
		Error struct {
			Code    string
			Details object
		}
	}
	s.call(status, method, path, body, &failure)
	if failure.Error.Code != code {
		s.t.Fatalf("%s %s: error %s, want %s", method, path, failure.Error.Code, code)
	}
	return failure.Error.Details
}

func (s *session) ensure(outcome string, body object) {
	s.t.Helper()
	var got struct {
		Outcome, State string
		SharedSubPath  string `json:"shared_subpath"`
	}
	s.call(200, "PUT", "", body, &got)
	s.sharedSubPath = got.SharedSubPath
	if got.Outcome != outcome || got.State != "READY" {
		s.t.Fatalf("ensure: %+v, want %s and READY", got, outcome)
	}
}

// run runs a script that must succeed and returns its output. execID may be
// empty.
func (s *session) run(execID, script string) string {
	s.t.Helper()
	var got struct {
		Status         string
		ExitCode       *int `json:"exit_code"`
		Stdout, Stderr []byte
	}
	s.call(200, "POST", "/exec", object{"exec_id": execID, "command": []string{"bash", "-c", script}}, &got)
	if got.Status != "completed" || got.ExitCode == nil || *got.ExitCode != 0 {
		s.t.Fatalf("%s: %s, exit code %v: %s", script, got.Status, got.ExitCode, got.Stderr)
	}
	return string(got.Stdout)
}

func (s *session) wantOutput(script, want string) {
	s.t.Helper()
	if got := s.run("", script); got != want {
		s.t.Fatalf("%s: output %q, want %q", script, got, want)
	}
}

func (s *session) checkpoint(gen int64, unchanged bool) {
	s.t.Helper()
	var got struct {
		Gen       int64
		Unchanged bool
	}
	s.call(200, "POST", "/checkpoints", object{}, &got)
	if got.Gen != gen || got.Unchanged != unchanged {
		s.t.Fatalf("checkpoint: %+v, want generation %d, unchanged %t", got, gen, unchanged)
	}
}

// parents returns the parent of every generation.
func (s *session) parents() map[int64]int64 {
	s.t.Helper()
	var got struct {
		Generations []struct {
			Gen    int64
			Parent int64 `json:"parent_gen"`
		}
	}
	s.call(200, "GET", "/generations", nil, &got)
	parents := map[int64]int64{}
	for _, g := range got.Generations {
		parents[g.Gen] = g.Parent
	}
	return parents
}

// pod waits until the session has exactly one Pod, as replaced ones take a
// moment to disappear, and returns it.
func (s *session) pod() *corev1.Pod {
	s.t.Helper()
	selector := kube.LabelSessionKey + "=" + hakoniwa.SessionKey(namespace, s.id)
	deadline := time.Now().Add(time.Minute)
	for {
		pods, err := cluster.CoreV1().Pods(sandboxNamespace).List(s.t.Context(), metav1.ListOptions{LabelSelector: selector})
		must(s.t, err)
		if len(pods.Items) == 1 {
			return &pods.Items[0]
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("session has %d pods, want 1", len(pods.Items))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestEnsure(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{})
	first := s.pod()
	s.ensure("unchanged", object{})
	if again := s.pod(); again.UID != first.UID {
		t.Error("the second ensure replaced the pod")
	}
	if len(first.Labels) != 2 || first.Labels[kube.LabelInstance] == "" {
		t.Errorf("labels = %v, want only the session key and the instance", first.Labels)
	}
	encoded, err := json.Marshal(first)
	must(t, err)
	if strings.Contains(string(encoded), s.id) {
		t.Error("the pod contains the raw session ID")
	}
	s.wantError(409, "spec_conflict", "PUT", "", object{"env": object{"A": "b"}})
	if status, _ := s.request(t.Context(), "HAKONIWA_E2E_OTHER_API_KEY", "GET", "", nil); status != 404 {
		t.Errorf("another namespace gets status %d, want 404", status)
	}
}

func TestExec(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{})
	for range 2 { // the repetition must not run it again
		if got := s.run("append", "echo line >> file; cat file"); got != "line\n" {
			t.Fatalf("output = %q, want one line", got)
		}
	}
	s.wantOutput("cat file", "line\n")

	// The process leaves the session and process group of the command. That it
	// is there at first shows that the check finds it.
	const find = `grep -lx sleep /proc/[0-9]*/comm 2>/dev/null | wc -l`
	s.wantOutput(`setsid sleep 4321 </dev/null >/dev/null 2>&1 &
		until [ "$(`+find+`)" = 1 ]; do :; done; echo running`, "running\n")
	s.wantOutput(find, "0\n")
}

func TestCancelExec(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{})
	// Also what has left the process group of the command.
	s.call(202, "POST", "/exec", object{
		"exec_id": "endless", "wait_seconds": 1,
		"command": []string{"bash", "-c", "setsid sleep 4321 & echo started; wait"},
	}, nil)
	var got struct {
		Status string
		Stdout []byte
	}
	s.call(200, "GET", "/execs/endless", nil, &got)
	if got.Status != "running" || string(got.Stdout) != "started\n" {
		t.Errorf("result = %s, %q", got.Status, got.Stdout)
	}
	s.call(200, "POST", "/execs/endless/cancel", nil, &got)
	if got.Status != "canceled" {
		t.Errorf("status = %s", got.Status)
	}
	s.wantOutput(`grep -lx sleep /proc/[0-9]*/comm 2>/dev/null | wc -l`, "0\n")
}

// TestCheckpoints is the part that also runs on Azurite.
func TestCheckpoints(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", "echo one > file; mkdir dir; ln -s ../file dir/link")
	s.checkpoint(1, false)
	s.checkpoint(1, true)
	s.run("", "echo two > file; echo new > added")
	s.checkpoint(2, false)
	before := s.pod()

	var restored struct {
		HeadGen int64 `json:"head_gen"`
	}
	s.call(200, "POST", "/restore", object{"gen": 1}, &restored)
	if restored.HeadGen != 1 {
		t.Errorf("head = %d, want 1", restored.HeadGen)
	}
	s.wantOutput("cat dir/link; ls", "one\ndir\nfile\n")
	if after := s.pod(); after.UID == before.UID {
		t.Error("restore kept the pod")
	}
	if parents := s.parents(); len(parents) != 2 || parents[2] != 1 {
		t.Errorf("parents by generation = %v, want 1 and 2", parents)
	}

	s.run("", "echo three > file")
	s.checkpoint(3, false)
	if parent, ok := s.parents()[3]; !ok || parent != 1 {
		t.Errorf("parent of generation 3 = %d, want 1", parent)
	}
}

// Whether a file changed is told by its inode number and times, which the
// filesystem of the sandbox must report alike even after the kernel forgot them.
func TestUnchangedFilesAreRecognized(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{})
	timed := func(what string, do func()) {
		start := time.Now()
		do()
		t.Logf("%s: %s", what, time.Since(start).Round(time.Millisecond))
	}
	t.Logf("filesystem: %s", s.run("", "stat -f -c %T /workspace; grep -E ' (/workspace|/hk/archive) ' /proc/mounts"))
	timed("create 10,000 files of 200 MB", func() {
		s.run("", `mkdir -p d/{0..99} && head -c 200M /dev/urandom | split -a 4 -d -b 20972 - f && ls f* | wc -l &&
			for i in {0..99}; do mv f*"$(printf %02d "$i")" "d/$i/"; done; ln d/0/f0000 hard; ln -s hard soft`)
	})
	timed("full checkpoint", func() { s.checkpoint(1, false) })
	const metadata = "find . -printf '%p %i %n %s %T@ %C@\\n' | sort | sha256sum"
	before := s.run("", metadata)
	s.run("", "head -c 800M /dev/zero > /tmp/pressure; cat /tmp/pressure > /dev/null; rm /tmp/pressure; cat d/*/* > /dev/null")
	if after := s.run("", metadata); after != before {
		t.Error("inode numbers or times changed by themselves")
	}
	timed("unchanged checkpoint", func() { s.checkpoint(1, true) })
	s.run("", "echo x >> d/50/f0050")
	timed("incremental checkpoint", func() { s.checkpoint(2, false) })
	timed("restore", func() { s.call(200, "POST", "/restore", object{"gen": 2}, nil) })
	timed("unchanged checkpoint after the restore", func() { s.checkpoint(2, true) })
}

func TestSandboxHasItsOwnKernel(t *testing.T) {
	class := os.Getenv("HAKONIWA_E2E_RUNTIME_CLASS")
	if class == "" {
		t.Skip("sandboxes are not in VMs")
	}
	s := newSession(t)
	s.ensure("created", object{})
	if got := s.pod().Spec.RuntimeClassName; got == nil || *got != class {
		t.Errorf("RuntimeClass = %v, want %s", got, class)
	}
	nodes, err := cluster.CoreV1().Nodes().List(t.Context(), metav1.ListOptions{})
	must(t, err)
	kernel := strings.TrimSpace(s.run("", "uname -r"))
	for _, node := range nodes.Items {
		if node.Status.NodeInfo.KernelVersion == kernel {
			t.Errorf("the sandbox has the kernel of its node, %s", kernel)
		}
	}
}

func TestDestroyAndReattach(t *testing.T) {
	s := newSession(t)
	s.ensure("created", object{})
	s.run("", "echo saved > file")
	s.checkpoint(1, false)
	s.run("", "echo unsaved > file")
	s.call(204, "DELETE", "", nil, nil)
	s.wantError(409, "session_destroyed", "PUT", "", object{})
	s.ensure("reattached", object{"on_destroyed": "reattach"})
	s.wantOutput("cat file", "saved\n")
}
