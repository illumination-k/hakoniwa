package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// server stands in for "hakoniwa serve". Scripts run on this machine, and
// generations are numbers only.
type server struct {
	t   *testing.T
	dir string

	mu       sync.Mutex
	gens     map[string]int64
	restored []string
	busy     bool // refuses the next destroy
	deleted  []string
	canceled chan string
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, rest, _ := strings.Cut(r.URL.Path, "/v1/sessions/")
	id, action, _ := strings.Cut(rest, "/")
	var in struct {
		Command []string
		Gen     int64
	}
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			s.t.Error(err)
		}
	}
	var out any = sandbox{ID: id, State: "READY"}
	dir := filepath.Join(s.dir, id)
	switch {
	case r.Method == http.MethodDelete:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.busy {
			s.busy = false
			w.WriteHeader(http.StatusConflict)
			out = map[string]apiError{"error": {Code: "busy", Retryable: true}}
			break
		}
		s.deleted = append(s.deleted, id)
		w.WriteHeader(http.StatusNoContent)
		return
	case action == "" && r.Method == http.MethodPut:
		if err := os.MkdirAll(dir, 0o750); err != nil { //nolint:gosec // the IDs are those of the demo
			s.t.Error(err)
		}
	case action == "exec" && in.Command[2] == "endless":
		w.WriteHeader(http.StatusAccepted)
		out = execResult{Status: "running"}
	case action == "exec":
		cmd := exec.CommandContext(r.Context(), in.Command[0], in.Command[1:]...) //nolint:gosec // of the test
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x")
		output, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil {
			s.t.Error(err)
			return
		}
		out = execResult{Status: "completed", ExitCode: new(cmd.ProcessState.ExitCode()), Stdout: output}
	case action == "checkpoints":
		s.mu.Lock()
		s.gens[id]++
		out = map[string]int64{"gen": s.gens[id]}
		s.mu.Unlock()
	case action == "restore":
		s.mu.Lock()
		s.restored = append(s.restored, id)
		s.mu.Unlock()
	case strings.HasSuffix(action, "/cancel"):
		s.canceled <- action
	case strings.HasPrefix(action, "execs/"):
		out = execResult{Status: "running", Stdout: []byte("so far")}
	}
	if err := json.NewEncoder(w).Encode(out); err != nil {
		s.t.Error(err)
	}
}

func newTestDemo(t *testing.T, script string) (*demo, *server) {
	t.Helper()
	s := &server{t: t, dir: t.TempDir(), gens: map[string]int64{}, canceled: make(chan string, 1)}
	api := httptest.NewServer(s)
	t.Cleanup(api.Close)
	model, err := newScripted([]byte(script), 0)
	must(t, err)
	return newDemo(model, "", &sandboxes{url: api.URL}), s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (d *demo) waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		d.mu.Lock()
		ok, changed := done(), d.changed
		d.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal("timeout: " + what)
		}
	}
}

func (d *demo) ask(t *testing.T, text string) {
	t.Helper()
	must(t, d.send(t.Context(), text))
	d.waitUntil(t, text, func() bool { return !d.view.Busy })
}

func kinds(events []event) string {
	all := make([]string, 0, len(events))
	for _, e := range events {
		all = append(all, e.Kind)
	}
	return strings.Join(all, " ")
}

func TestDelegateFollowUpAndRestore(t *testing.T) {
	d, s := newTestDemo(t, `{
		"go": [
			{"tool": "delegate", "input": {"tasks": [{"title": "A", "task": "a"}, {"title": "B", "task": "b"}]}}, {"text": "1"},
			{"tool": "delegate", "input": {"tasks": [{"session": "$1", "title": "A", "task": "more"}, {"session": "$2", "title": "B", "task": "more"}]}}, {"text": "2"}
		],
		"a": [{"tool": "run", "input": {"script": "echo a > file; exit 3"}}, {"text": "done"}, {"text": "done"}],
		"b": [{"text": "done"}, {"tool": "run", "input": {"script": "echo b > file"}}, {"text": "done"}]
	}`)
	d.ask(t, "go")
	d.ask(t, "on")
	if got := kinds(d.view.Events); got != "user text user text" {
		t.Errorf("main = %s: %+v", got, d.view.Events)
	}
	if len(d.view.Sessions) != 2 {
		t.Fatalf("%d sessions", len(d.view.Sessions))
	}
	a, b := d.view.Sessions[0], d.view.Sessions[1]
	if got := kinds(a.Events); got != "user run text checkpoint user text checkpoint" {
		t.Fatalf("A = %s", got)
	}
	if got := kinds(b.Events); got != "user text checkpoint user run text checkpoint" {
		t.Fatalf("B = %s", got)
	}
	if !a.Events[1].Failed || b.Events[4].Failed {
		t.Error("only the command of A fails")
	}
	if diff := a.Events[3].Output; !strings.Contains(diff, "+a\n") {
		t.Errorf("diff = %q", diff)
	}

	first := a.conversations[1]
	must(t, d.restore(t.Context(), a.ID, 1))
	if len(s.restored) != 1 || a.Gen != 1 || a.conversation != first {
		t.Errorf("restored %v, generation %d, conversation %s", s.restored, a.Gen, a.conversation)
	}
	if !strings.Contains(d.news, a.ID+" back to generation 1.") {
		t.Errorf("news = %q", d.news)
	}
	if err := d.restore(t.Context(), a.ID, 9); err == nil {
		t.Error("an unknown generation was restored")
	}
}

func TestStopKillsTheCommand(t *testing.T) {
	d, s := newTestDemo(t, `{
		"go": [{"tool": "delegate", "input": {"tasks": [{"title": "A", "task": "a"}]}}],
		"a": [{"tool": "run", "input": {"script": "endless"}}]
	}`)
	must(t, d.send(t.Context(), "go"))
	d.waitUntil(t, "output", func() bool {
		return len(d.view.Sessions) == 1 && len(d.view.Sessions[0].Events) == 2 && d.view.Sessions[0].Events[1].Output == "so far"
	})
	if err := d.send(t.Context(), "more"); err == nil {
		t.Error("a message was accepted meanwhile")
	}
	d.stop()
	<-s.canceled
	d.waitUntil(t, "the end", func() bool { return !d.view.Busy && !d.view.Sessions[0].Working })
	if got := d.view.Sessions[0].Events[1]; !got.Failed || !strings.HasPrefix(got.Output, "so far") {
		t.Errorf("%+v", got)
	}
}

func TestCloseDestroysTheSandboxes(t *testing.T) {
	d, s := newTestDemo(t, `{
		"go": [{"tool": "delegate", "input": {"tasks": [{"title": "A", "task": "a"}, {"title": "B", "task": "b"}]}}],
		"a": [{"tool": "run", "input": {"script": "endless"}}],
		"b": [{"text": "done"}]
	}`)
	must(t, d.send(t.Context(), "go"))
	d.waitUntil(t, "B", func() bool { return len(d.view.Sessions) == 2 && d.view.Sessions[1].Gen == 1 })
	s.mu.Lock()
	s.busy = true
	s.mu.Unlock()
	must(t, d.close(t.Context()))
	if d.view.Busy || len(s.deleted) != 2 {
		t.Errorf("busy = %v, deleted %v", d.view.Busy, s.deleted)
	}
}

func TestDemoScript(t *testing.T) {
	content, err := os.ReadFile("demo.json")
	must(t, err)
	_, err = newScripted(content, 0)
	must(t, err)
}
