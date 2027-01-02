package agent_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa/internal/agent"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
	"github.com/illumination-k/hakoniwa/internal/fake"
)

const (
	maxBytes = 10 << 20
	maxFiles = 1000
)

// sandbox is an agent served over HTTP. As it is not PID 1, stopping processes
// is replaced by a counter.
type sandbox struct {
	*agentapi.Client
	config  agent.Config
	url     string
	stops   atomic.Int64
	stopErr atomic.Pointer[error]
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	return newSandboxOn(t, t.TempDir(), false)
}

func newSandboxOn(t *testing.T, workspace string, reused bool) *sandbox {
	t.Helper()
	s := &sandbox{config: agent.Config{
		Credentials:  agentapi.Credentials{Token: "token", SessionKey: "key", Epoch: 1},
		WorkspaceDir: workspace,
		TmpDir:       t.TempDir(),
		ArchiveDir:   t.TempDir(),
		Env:          []string{"PATH=" + os.Getenv("PATH"), "BASE=base"},

		WorkspaceReused: reused,
	}}
	s.config.StopProcesses = func(context.Context) error {
		s.stops.Add(1)
		if err := s.stopErr.Load(); err != nil {
			return *err
		}
		return nil
	}
	a, err := agent.New(s.config)
	must(t, err)
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	s.url = server.URL
	s.Client = agentapi.NewClient(server.Client(), server.URL, s.config.Credentials)
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantCode(t *testing.T, what string, err error, want agentapi.ErrorCode) {
	t.Helper()
	failure, ok := errors.AsType[*agentapi.Error](err)
	if !ok || failure.Code != want {
		t.Errorf("%s: error = %v, want code %s", what, err, want)
	}
}

func (s *sandbox) write(t *testing.T, name, content string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(s.config.WorkspaceDir, name), []byte(content), 0o600))
}

func (s *sandbox) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(s.config.WorkspaceDir, name))
	return err == nil
}

func (s *sandbox) archives(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(s.config.ArchiveDir)
	must(t, err)
	return len(entries)
}

func shell(id, script string) agentapi.ExecRequest {
	return agentapi.ExecRequest{ExecID: id, Command: []string{"sh", "-c", script}}
}

func (s *sandbox) run(t *testing.T, req agentapi.ExecRequest) *agentapi.ExecResult {
	t.Helper()
	result, err := s.Exec(t.Context(), req)
	must(t, err)
	return result
}

// block starts a command that runs until the returned function is called.
func (s *sandbox) block(t *testing.T, id string) (release func(), result <-chan *agentapi.ExecResult) {
	t.Helper()
	results := make(chan *agentapi.ExecResult, 1)
	go func() {
		defer close(results)
		r, err := s.Exec(t.Context(), shell(id, "touch started; until [ -e release ]; do sleep 0.01; done; rm started release; echo done"))
		if err != nil {
			t.Error(err)
			return
		}
		results <- r
	}()
	for !s.exists("started") {
		if t.Context().Err() != nil {
			t.Fatal("the command did not start")
		}
		time.Sleep(time.Millisecond)
	}
	return func() { s.write(t, "release", "") }, results
}

func TestRequestsMustBeSigned(t *testing.T) {
	s := newSandbox(t)
	other := s.config.Credentials
	other.Epoch++
	client := agentapi.NewClient(http.DefaultClient, s.url, other)
	must(t, client.Health(t.Context()))
	_, execErr := client.Exec(t.Context(), shell("e1", "touch ran"))
	_, getErr := client.GetExec(t.Context(), "e1")
	_, prepareErr := client.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: "op", MaxBytes: 1, MaxFiles: maxFiles})
	_, statusErr := client.Status(t.Context())
	for name, err := range map[string]error{
		"status":        statusErr,
		"exec":          execErr,
		"get exec":      getErr,
		"prepare":       prepareErr,
		"commit-upload": client.CommitUpload(t.Context(), "op", agentapi.UploadRequest{}),
		"finish":        client.FinishCheckpoint(t.Context(), "op"),
		"restore":       client.Restore(t.Context(), agentapi.RestoreRequest{}),
	} {
		wantCode(t, name, err, agentapi.CodeUnauthorized)
	}
	if s.exists("ran") {
		t.Error("an unsigned command ran")
	}
}

func TestExecEnvironment(t *testing.T) {
	s := newSandbox(t)
	must(t, os.Mkdir(filepath.Join(s.config.WorkspaceDir, "sub"), 0o750))
	result := s.run(t, agentapi.ExecRequest{
		ExecID:  "e1",
		Command: []string{"sh", "-c", `cat; echo "$BASE $EXTRA $TMPDIR $(pwd)"; echo problem >&2; exit 3`},
		Cwd:     "sub",
		Env:     map[string]string{"EXTRA": "extra"},
		Stdin:   []byte("input\n"),
	})
	want := fmt.Sprintf("input\nbase extra %s %s/sub\n", s.config.TmpDir, s.config.WorkspaceDir)
	if string(result.Stdout) != want || string(result.Stderr) != "problem\n" {
		t.Errorf("stdout = %q, stderr = %q, want %q and %q", result.Stdout, result.Stderr, want, "problem\n")
	}
	if result.Status != agentapi.ExecCompleted || result.ExitCode == nil || *result.ExitCode != 3 || result.FinishedAt == nil {
		t.Errorf("result = %+v, want completed with exit code 3", result)
	}
	if got := s.stops.Load(); got != 2 {
		t.Errorf("processes were stopped %d times, want before and after the command", got)
	}
}

func TestExecOutcomes(t *testing.T) {
	s := newSandbox(t)
	if r := s.run(t, shell("signal", "kill -TERM $$")); r.Status != agentapi.ExecCompleted || r.ExitCode == nil || *r.ExitCode != 143 {
		t.Errorf("killed by a signal: %+v, want completed with exit code 143", r)
	}
	r := s.run(t, agentapi.ExecRequest{ExecID: "missing", Command: []string{"no-such-command"}})
	if r.Status != agentapi.ExecFailed || r.Error == "" || r.ExitCode != nil {
		t.Errorf("missing command: %+v, want failed with an error", r)
	}
	// The input does not fit a pipe and is never read.
	ignored := shell("ignored-stdin", "exit 0")
	ignored.Stdin = make([]byte, agentapi.MaxStdinBytes)
	if r := s.run(t, ignored); r.Status != agentapi.ExecCompleted || *r.ExitCode != 0 {
		t.Errorf("ignored stdin: %+v, want completed with exit code 0", r)
	}
	slow := shell("slow", "echo before; sleep 1000")
	slow.TimeoutSeconds = 1
	if r := s.run(t, slow); r.Status != agentapi.ExecTimedOut || string(r.Stdout) != "before\n" || r.ExitCode != nil {
		t.Errorf("timeout: %+v, want timed_out with the output so far", r)
	}
}

func TestExecRejectsBadRequests(t *testing.T) {
	s := newSandbox(t)
	for name, tt := range map[string]struct {
		change func(*agentapi.ExecRequest)
		want   agentapi.ErrorCode
	}{
		"no ID":            {func(r *agentapi.ExecRequest) { r.ExecID = "" }, agentapi.CodeBadRequest},
		"malformed ID":     {func(r *agentapi.ExecRequest) { r.ExecID = "a/b" }, agentapi.CodeBadRequest},
		"no command":       {func(r *agentapi.ExecRequest) { r.Command = nil }, agentapi.CodeBadRequest},
		"negative timeout": {func(r *agentapi.ExecRequest) { r.TimeoutSeconds = -1 }, agentapi.CodeBadRequest},
		"long timeout":     {func(r *agentapi.ExecRequest) { r.TimeoutSeconds = 1801 }, agentapi.CodeBadRequest},
		"large stdin":      {func(r *agentapi.ExecRequest) { r.Stdin = make([]byte, agentapi.MaxStdinBytes+1) }, agentapi.CodeTooLarge},
		"large request":    {func(r *agentapi.ExecRequest) { r.Stdin = make([]byte, agentapi.MaxBodyBytes) }, agentapi.CodeTooLarge},
	} {
		req := shell("e1", "true")
		tt.change(&req)
		_, err := s.Exec(t.Context(), req)
		wantCode(t, name, err, tt.want)
	}
}

func TestExecIsIdempotent(t *testing.T) {
	s := newSandbox(t)
	release, first := s.block(t, "e1")

	running, err := s.GetExec(t.Context(), "e1")
	must(t, err)
	if running.Status != agentapi.ExecRunning {
		t.Errorf("status = %s, want running", running.Status)
	}
	_, err = s.Exec(t.Context(), shell("e2", "true"))
	wantCode(t, "another exec", err, agentapi.CodeBusy)

	// A client that gives up does not stop the command...
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err = s.Exec(short, shell("e1", "echo again")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want DeadlineExceeded", err)
	}
	// ...and repeating the request joins it.
	joined := make(chan *agentapi.ExecResult, 1)
	go func() {
		r, err := s.Exec(t.Context(), shell("e1", "echo again"))
		if err != nil {
			t.Error(err)
		}
		joined <- r
	}()
	release()
	for name, r := range map[string]*agentapi.ExecResult{
		"first":    <-first,
		"joined":   <-joined,
		"repeated": s.run(t, shell("e1", "echo again")),
	} {
		if r == nil || string(r.Stdout) != "done\n" {
			t.Errorf("%s: result = %+v, want the output of the first run", name, r)
		}
	}
	// The ID of the rejected exec is still free.
	if r := s.run(t, shell("e2", "echo second")); string(r.Stdout) != "second\n" {
		t.Errorf("e2 = %+v, want it to run", r)
	}
}

func TestKeepsLast32Execs(t *testing.T) {
	s := newSandbox(t)
	for i := range agentapi.KeptExecs + 1 {
		s.run(t, shell(fmt.Sprintf("e%d", i), fmt.Sprintf("echo %d", i)))
	}
	_, err := s.GetExec(t.Context(), "e0")
	wantCode(t, "the oldest exec", err, agentapi.CodeNotFound)
	for i := 1; i <= agentapi.KeptExecs; i++ {
		r, err := s.GetExec(t.Context(), fmt.Sprintf("e%d", i))
		if err != nil || string(r.Stdout) != fmt.Sprintf("%d\n", i) {
			t.Errorf("e%d = %+v, %v", i, r, err)
		}
	}
}

func TestOutputIsTruncatedToTheEnd(t *testing.T) {
	s := newSandbox(t)
	r := s.run(t, shell("e1", "head -c 3000000 /dev/zero | tr '\\0' x; printf end; head -c 1048576 /dev/zero >&2"))
	if len(r.Stdout) != agentapi.MaxOutputBytes || !r.StdoutTruncated || !bytes.HasSuffix(r.Stdout, []byte("xxxend")) {
		t.Errorf("stdout: %d bytes, truncated = %v, want the last 1 MiB", len(r.Stdout), r.StdoutTruncated)
	}
	if len(r.Stderr) != agentapi.MaxOutputBytes || r.StderrTruncated {
		t.Errorf("stderr: %d bytes, truncated = %v, want exactly 1 MiB, complete", len(r.Stderr), r.StderrTruncated)
	}
}

func TestLeftoverProcessesPreventOperations(t *testing.T) {
	s := newSandbox(t)
	err := errors.New("stuck")
	s.stopErr.Store(&err)
	if r := s.run(t, shell("e1", "touch ran")); r.Status != agentapi.ExecFailed || s.exists("ran") {
		t.Errorf("exec = %+v, want failed without running", r)
	}
	_, prepareErr := s.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: "op", MaxBytes: maxBytes, MaxFiles: maxFiles})
	wantCode(t, "prepare", prepareErr, agentapi.CodeNotQuiescent)
	s.stopErr.Store(nil)
	if r := s.run(t, shell("e2", "true")); r.Status != agentapi.ExecCompleted {
		t.Errorf("exec after recovery = %+v, want completed", r)
	}
}

// storage is the coordinator's side of a transfer.
type storage struct{ *fake.Store }

func newStorage(t *testing.T) storage {
	t.Helper()
	store := fake.NewStore()
	t.Cleanup(store.Close)
	return storage{store}
}

func (s storage) presignPut(t *testing.T, p *agentapi.PrepareResponse) agentapi.UploadRequest {
	t.Helper()
	sum, err := hex.DecodeString(p.SHA256)
	must(t, err)
	presigned, err := s.PresignPut(t.Context(), "archive", sum, p.Bytes, time.Minute)
	must(t, err)
	return agentapi.UploadRequest{URL: presigned.URL, Headers: presigned.SignedHeaders}
}

func (s storage) presignGet(t *testing.T, key string, p *agentapi.PrepareResponse) agentapi.RestoreRequest {
	t.Helper()
	url, err := s.PresignGet(t.Context(), key, time.Minute)
	must(t, err)
	return agentapi.RestoreRequest{URL: url, SHA256: p.SHA256, Bytes: p.Bytes, MaxBytes: maxBytes, MaxFiles: maxFiles}
}

func (s *sandbox) prepare(t *testing.T, opID string) *agentapi.PrepareResponse {
	t.Helper()
	p, err := s.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: opID, MaxBytes: maxBytes, MaxFiles: maxFiles})
	must(t, err)
	return p
}

func TestCheckpointAndRestore(t *testing.T) {
	s, store := newSandbox(t), newStorage(t)
	s.write(t, "file", "content")
	s.write(t, ".env", "secret")

	p := s.prepare(t, "op1")
	if p.Content.FileCount != 1 || strings.Join(p.Content.Roots, ",") != "workspace" || strings.Join(p.Content.ExcludesApplied, ",") != "secrets" {
		t.Errorf("content = %+v", p.Content)
	}
	if again := s.prepare(t, "op1"); again.SHA256 != p.SHA256 || s.archives(t) != 1 {
		t.Errorf("repeated prepare = %+v with %d archives, want the same one", again, s.archives(t))
	}
	upload := store.presignPut(t, p)
	must(t, s.CommitUpload(t.Context(), "op1", upload))
	info, err := store.Head(t.Context(), "archive")
	must(t, err)
	if hex.EncodeToString(info.SHA256) != p.SHA256 || info.Size != p.Bytes {
		t.Errorf("stored %x (%d bytes), want %s (%d bytes)", info.SHA256, info.Size, p.SHA256, p.Bytes)
	}
	// A repeated upload must not reach storage, which may refuse to overwrite.
	must(t, store.Delete(t.Context(), "archive"))
	must(t, s.CommitUpload(t.Context(), "op1", upload))
	if _, err = store.Head(t.Context(), "archive"); err == nil {
		t.Error("the archive was uploaded twice")
	}
	must(t, s.FinishCheckpoint(t.Context(), "op1"))
	must(t, s.FinishCheckpoint(t.Context(), "op1"))
	if s.archives(t) != 0 {
		t.Error("finish left the archive behind")
	}
	wantCode(t, "upload after finish", s.CommitUpload(t.Context(), "op1", upload), agentapi.CodeNotFound)

	// An unchanged workspace is recognized by its SHA-256.
	unchanged := s.prepare(t, "op2")
	if unchanged.SHA256 != p.SHA256 {
		t.Error("an unchanged workspace gives a different archive")
	}
	must(t, s.CommitUpload(t.Context(), "op2", store.presignPut(t, unchanged)))
	must(t, s.FinishCheckpoint(t.Context(), "op2"))

	target := newSandbox(t)
	target.write(t, "stale", "x")
	must(t, os.MkdirAll(filepath.Join(target.config.WorkspaceDir, "readonly/sub"), 0o750))
	must(t, os.Chmod(filepath.Join(target.config.WorkspaceDir, "readonly"), 0o500)) //nolint:gosec // on purpose
	must(t, target.Restore(t.Context(), store.presignGet(t, "archive", p)))
	if target.exists("stale") || target.exists("readonly") || target.exists(".env") || target.archives(t) != 0 {
		t.Error("restore did not leave exactly the archived files")
	}
	if r := target.run(t, shell("e1", "cat file")); string(r.Stdout) != "content" {
		t.Errorf("restored file = %q, want content", r.Stdout)
	}
}

// What an earlier sandbox left is gone once the workspace is used, and not
// before: until then that sandbox may still be the active one.
func TestReusedWorkspace(t *testing.T) {
	for name, use := range map[string]func(*testing.T, *sandbox){
		"exec": func(t *testing.T, s *sandbox) {
			if r := s.run(t, shell("e1", "ls -A; touch new")); len(r.Stdout) != 0 {
				t.Errorf("the first command sees %q", r.Stdout)
			}
			if r := s.run(t, shell("e2", "ls -A")); string(r.Stdout) != "new\n" {
				t.Errorf("the second command sees %q, want what the first one wrote", r.Stdout)
			}
		},
		"checkpoint": func(t *testing.T, s *sandbox) {
			if p := s.prepare(t, "op"); !p.Empty {
				t.Errorf("checkpoint = %+v, want it to be empty", p)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			old := newSandbox(t)
			old.write(t, "stale", "x")
			s := newSandboxOn(t, old.config.WorkspaceDir, true)
			_, err := s.Status(t.Context())
			must(t, err)
			wantCode(t, "restore", s.Restore(t.Context(), agentapi.RestoreRequest{
				URL: "http://storage.invalid", SHA256: strings.Repeat("0", 64), Bytes: 1, MaxBytes: 1, MaxFiles: maxFiles,
			}), agentapi.CodeStorage)
			if !old.exists("stale") {
				t.Error("files are gone although the workspace was not used")
			}
			use(t, s)
			if s.exists("stale") {
				t.Error("files of the earlier sandbox are left")
			}
		})
	}
}

func TestRestoreIntoReusedWorkspace(t *testing.T) {
	old, store := newSandbox(t), newStorage(t)
	old.write(t, "saved", "x")
	p := old.prepare(t, "op")
	must(t, old.CommitUpload(t.Context(), "op", store.presignPut(t, p)))
	old.write(t, "unsaved", "x")
	s := newSandboxOn(t, old.config.WorkspaceDir, true)
	must(t, s.Restore(t.Context(), store.presignGet(t, "archive", p)))
	if r := s.run(t, shell("e1", "ls -A")); string(r.Stdout) != "saved\n" {
		t.Errorf("files = %q, want only the archived one", r.Stdout)
	}
}

func TestCheckpointNeedsQuiescence(t *testing.T) {
	s := newSandbox(t)
	release, result := s.block(t, "e1")
	_, err := s.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: "op", MaxBytes: maxBytes, MaxFiles: maxFiles})
	wantCode(t, "prepare", err, agentapi.CodeBusy)
	wantCode(t, "restore", s.Restore(t.Context(), agentapi.RestoreRequest{
		URL: "http://storage.invalid", SHA256: strings.Repeat("0", 64), Bytes: 1, MaxBytes: 1, MaxFiles: maxFiles,
	}), agentapi.CodeBusy)
	release()
	<-result
	s.prepare(t, "op")
}

func TestStatus(t *testing.T) {
	s := newSandbox(t)
	want := func(want agentapi.Status) {
		t.Helper()
		got, err := s.Status(t.Context())
		must(t, err)
		if *got != want {
			t.Errorf("status = %+v, want %+v", *got, want)
		}
	}
	want(agentapi.Status{})
	release, result := s.block(t, "e1")
	want(agentapi.Status{RunningExecID: "e1"})
	release()
	<-result
	want(agentapi.Status{})

	s.prepare(t, "op1")
	want(agentapi.Status{Checkpointing: true})
	must(t, s.FinishCheckpoint(t.Context(), "op1"))
	want(agentapi.Status{})
}

func TestNewOperationDropsAbandonedCheckpoint(t *testing.T) {
	s := newSandbox(t)
	s.prepare(t, "op1")
	s.prepare(t, "op2")
	if got := s.archives(t); got != 1 {
		t.Errorf("%d archives, want only the newer", got)
	}
	s.run(t, shell("e1", "true"))
	if got := s.archives(t); got != 0 {
		t.Errorf("%d archives after an exec, want none", got)
	}
	wantCode(t, "upload", s.CommitUpload(t.Context(), "op2", agentapi.UploadRequest{}), agentapi.CodeNotFound)
}

func TestPrepareLimitsSize(t *testing.T) {
	s := newSandbox(t)
	s.write(t, "big", strings.Repeat("x", 100_000))
	_, err := s.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: "op", MaxBytes: 50_000, MaxFiles: maxFiles})
	wantCode(t, "prepare", err, agentapi.CodeTooLarge)
	if s.archives(t) != 0 {
		t.Error("the partial archive was left behind")
	}
}

func TestFileLimitAppliesBothWays(t *testing.T) {
	s, store := newSandbox(t), newStorage(t)
	s.write(t, "one", "")
	s.write(t, "two", "")
	_, err := s.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: "op1", MaxBytes: maxBytes, MaxFiles: 1})
	wantCode(t, "prepare", err, agentapi.CodeTooLarge)
	if s.archives(t) != 0 {
		t.Error("the partial archive was left behind")
	}

	p := s.prepare(t, "op2")
	must(t, s.CommitUpload(t.Context(), "op2", store.presignPut(t, p)))
	req := store.presignGet(t, "archive", p)
	req.MaxFiles = 1
	wantCode(t, "restore", s.Restore(t.Context(), req), agentapi.CodeTooLarge)
	req.MaxFiles = 2
	must(t, s.Restore(t.Context(), req))
}

func TestUploadFailuresCanBeRetried(t *testing.T) {
	s, store := newSandbox(t), newStorage(t)
	p := s.prepare(t, "op")

	wrong := *p
	wrong.SHA256 = strings.Repeat("0", 64)
	wantCode(t, "rejected by storage", s.CommitUpload(t.Context(), "op", store.presignPut(t, &wrong)), agentapi.CodeStorage)

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a redirect") }))
	defer elsewhere.Close()
	redirect := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
	defer redirect.Close()
	wantCode(t, "redirect", s.CommitUpload(t.Context(), "op", agentapi.UploadRequest{URL: redirect.URL}), agentapi.CodeStorage)

	err := s.CommitUpload(t.Context(), "op", agentapi.UploadRequest{URL: "http://127.0.0.1:1/?signature=hunter2"})
	wantCode(t, "unreachable", err, agentapi.CodeStorage)
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("the error reveals the presigned URL: %v", err)
	}
	must(t, s.CommitUpload(t.Context(), "op", store.presignPut(t, p)))
}

func TestRestoreRejectsWrongArchives(t *testing.T) {
	s, store := newSandbox(t), newStorage(t)
	s.write(t, "file", "content")
	garbage := []byte("not an archive")
	must(t, store.Create(t.Context(), "garbage", garbage))
	sum := sha256.Sum256(garbage)
	announced := &agentapi.PrepareResponse{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(garbage))}

	for name, change := range map[string]func(*agentapi.RestoreRequest){
		"wrong hash": func(r *agentapi.RestoreRequest) { r.SHA256 = strings.Repeat("0", 64) },
		"too short":  func(r *agentapi.RestoreRequest) { r.Bytes++ },
		"too long":   func(r *agentapi.RestoreRequest) { r.Bytes-- },
	} {
		req := store.presignGet(t, "garbage", announced)
		change(&req)
		wantCode(t, name, s.Restore(t.Context(), req), agentapi.CodeCorrupt)
		if !s.exists("file") {
			t.Fatalf("%s: the workspace was cleared for an archive that was never valid", name)
		}
	}
	wantCode(t, "missing object", s.Restore(t.Context(), store.presignGet(t, "missing", announced)), agentapi.CodeStorage)
	wantCode(t, "not an archive", s.Restore(t.Context(), store.presignGet(t, "garbage", announced)), agentapi.CodeCorrupt)
	if s.archives(t) != 0 {
		t.Error("a failed restore left its download behind")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	valid := newSandbox(t).config
	for name, change := range map[string]func(*agent.Config){
		"no token":               func(c *agent.Config) { c.Credentials.Token = "" },
		"no stopper":             func(c *agent.Config) { c.StopProcesses = nil },
		"relative workspace":     func(c *agent.Config) { c.WorkspaceDir = "workspace" },
		"missing directory":      func(c *agent.Config) { c.TmpDir += "/missing" },
		"archives in workspace":  func(c *agent.Config) { c.ArchiveDir = c.WorkspaceDir },
		"workspace contains tmp": func(c *agent.Config) { c.WorkspaceDir = filepath.Dir(c.TmpDir) },
	} {
		config := valid
		change(&config)
		if _, err := agent.New(config); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
