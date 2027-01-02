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
	"slices"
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
	s := &sandbox{config: agent.Config{
		Credentials:  agentapi.Credentials{Token: "token", SessionKey: "key", Epoch: 1},
		WorkspaceDir: t.TempDir(),
		TmpDir:       t.TempDir(),
		ArchiveDir:   t.TempDir(),
		ChunkBytes:   100,
		Env:          []string{"PATH=" + os.Getenv("PATH"), "BASE=base"},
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
	_, cancelErr := client.CancelExec(t.Context(), "e1")
	_, prepareErr := client.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: "op", MaxBytes: 1, MaxFiles: maxFiles})
	_, statusErr := client.Status(t.Context())
	for name, err := range map[string]error{
		"status":        statusErr,
		"exec":          execErr,
		"get exec":      getErr,
		"cancel exec":   cancelErr,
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

func TestRunningExecCanBeWatchedAndCanceled(t *testing.T) {
	s := newSandbox(t)
	results := make(chan *agentapi.ExecResult, 1)
	go func() {
		r, err := s.Exec(t.Context(), shell("e1", "echo out; echo err >&2; sleep 1000"))
		if err != nil {
			t.Error(err)
		}
		results <- r
	}()
	for {
		r, err := s.GetExec(t.Context(), "e1")
		if err == nil && string(r.Stdout) == "out\n" && string(r.Stderr) == "err\n" {
			if r.Status != agentapi.ExecRunning || r.FinishedAt != nil {
				t.Errorf("result = %+v, want it running", r)
			}
			break
		}
		if t.Context().Err() != nil {
			t.Fatal("the output did not appear")
		}
		time.Sleep(time.Millisecond)
	}
	canceled, err := s.CancelExec(t.Context(), "e1")
	must(t, err)
	for name, r := range map[string]*agentapi.ExecResult{"cancel": canceled, "exec": <-results} {
		if r == nil || r.Status != agentapi.ExecCanceled || string(r.Stdout) != "out\n" || r.ExitCode != nil || r.FinishedAt == nil {
			t.Errorf("%s: result = %+v, want canceled with the output so far", name, r)
		}
	}

	s.run(t, shell("e2", "echo two"))
	ended, err := s.CancelExec(t.Context(), "e2")
	must(t, err)
	if ended.Status != agentapi.ExecCompleted || string(ended.Stdout) != "two\n" {
		t.Errorf("result = %+v, want it unchanged", ended)
	}
	_, err = s.CancelExec(t.Context(), "e3")
	wantCode(t, "unknown exec", err, agentapi.CodeNotFound)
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

// presignPut stores the chunks as key.0, key.1 and so on.
func (s storage) presignPut(t *testing.T, key string, p *agentapi.PrepareResponse) agentapi.UploadRequest {
	t.Helper()
	var req agentapi.UploadRequest
	for i, chunk := range p.Chunks {
		sum, err := hex.DecodeString(chunk.SHA256)
		must(t, err)
		presigned, err := s.PresignPut(t.Context(), fmt.Sprintf("%s.%d", key, i), sum, chunk.Bytes, time.Minute)
		must(t, err)
		req.Chunks = append(req.Chunks, agentapi.Upload{URL: presigned.URL, Headers: presigned.SignedHeaders})
	}
	return req
}

func (s storage) presignGet(t *testing.T, key string, p *agentapi.PrepareResponse) agentapi.DownloadLayer {
	t.Helper()
	var layer agentapi.DownloadLayer
	for i, chunk := range p.Chunks {
		url, err := s.PresignGet(t.Context(), fmt.Sprintf("%s.%d", key, i), time.Minute)
		must(t, err)
		layer.Chunks = append(layer.Chunks, agentapi.Download{URL: url, Chunk: chunk})
	}
	return layer
}

func restoreRequest(opID string, layers ...agentapi.DownloadLayer) agentapi.RestoreRequest {
	return agentapi.RestoreRequest{OpID: opID, Layers: layers, MaxBytes: maxBytes, MaxFiles: maxFiles}
}

func (s *sandbox) prepare(t *testing.T, opID, headOpID string) *agentapi.PrepareResponse {
	t.Helper()
	p, err := s.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: opID, HeadOpID: headOpID, MaxBytes: maxBytes, MaxFiles: maxFiles})
	must(t, err)
	return p
}

func TestCheckpointAndRestore(t *testing.T) {
	s, store := newSandbox(t), newStorage(t)
	s.write(t, "file", "content")
	s.write(t, ".env", "secret")

	p := s.prepare(t, "op1", "")
	if p.Unchanged || p.Keep != 0 || len(p.Chunks) < 2 {
		t.Errorf("prepared %+v, want everything in several chunks", p)
	}
	if p.Content.FileCount != 1 || strings.Join(p.Content.Roots, ",") != "workspace" || strings.Join(p.Content.ExcludesApplied, ",") != "secrets" {
		t.Errorf("content = %+v", p.Content)
	}
	if again := s.prepare(t, "op1", ""); !slices.Equal(again.Chunks, p.Chunks) || s.archives(t) != 1 {
		t.Errorf("repeated prepare = %+v with %d archives, want the same one", again, s.archives(t))
	}
	upload := store.presignPut(t, "archive", p)
	must(t, s.CommitUpload(t.Context(), "op1", upload))
	for i, chunk := range p.Chunks {
		info, err := store.Head(t.Context(), fmt.Sprintf("archive.%d", i))
		must(t, err)
		if hex.EncodeToString(info.SHA256) != chunk.SHA256 || info.Size != chunk.Bytes {
			t.Errorf("stored %x (%d bytes), want %+v", info.SHA256, info.Size, chunk)
		}
	}
	// A repeated upload must not reach storage, which may refuse to overwrite.
	stored, err := store.Get(t.Context(), "archive.0")
	must(t, err)
	must(t, store.Delete(t.Context(), "archive.0"))
	must(t, s.CommitUpload(t.Context(), "op1", upload))
	if _, err = store.Head(t.Context(), "archive.0"); err == nil {
		t.Error("the archive was uploaded twice")
	}
	must(t, store.Create(t.Context(), "archive.0", stored))
	must(t, s.FinishCheckpoint(t.Context(), "op1"))
	must(t, s.FinishCheckpoint(t.Context(), "op1"))
	if s.archives(t) != 0 {
		t.Error("finish left the archive behind")
	}
	wantCode(t, "upload after finish", s.CommitUpload(t.Context(), "op1", upload), agentapi.CodeNotFound)

	target := newSandbox(t)
	target.write(t, "stale", "x")
	must(t, os.MkdirAll(filepath.Join(target.config.WorkspaceDir, "readonly/sub"), 0o750))
	must(t, os.Chmod(filepath.Join(target.config.WorkspaceDir, "readonly"), 0o500)) //nolint:gosec // on purpose
	must(t, target.Restore(t.Context(), restoreRequest("op1", store.presignGet(t, "archive", p))))
	if target.exists("stale") || target.exists("readonly") || target.exists(".env") {
		t.Error("restore did not leave exactly the archived files")
	}
	if r := target.run(t, shell("e1", "cat file")); string(r.Stdout) != "content" {
		t.Errorf("restored file = %q, want content", r.Stdout)
	}
}

// The agent is not told whether a checkpoint became a generation. It finds out by
// which one the next checkpoint is to be compared with.
func TestCheckpointBuildsOnHead(t *testing.T) {
	s, store := newSandbox(t), newStorage(t)
	want := func(p *agentapi.PrepareResponse, unchanged bool, keep int) *agentapi.PrepareResponse {
		t.Helper()
		if p.Unchanged != unchanged || p.Keep != keep || (len(p.Chunks) == 0) != unchanged {
			t.Errorf("prepared %+v, want unchanged = %t, keep %d", p, unchanged, keep)
		}
		return p
	}
	upload := func(opID string, p *agentapi.PrepareResponse) {
		t.Helper()
		must(t, s.CommitUpload(t.Context(), opID, store.presignPut(t, opID, p)))
		must(t, s.FinishCheckpoint(t.Context(), opID))
	}
	want(s.prepare(t, "op0", ""), true, 0)
	if s.archives(t) != 0 {
		t.Error("the archive of an empty workspace was left behind")
	}
	// Large enough for small changes to go into a layer of their own.
	s.write(t, "large", strings.Repeat("x", 3<<20))
	first := want(s.prepare(t, "op1", ""), false, 0)
	upload("op1", first)
	want(s.prepare(t, "op2", "op1"), true, 0)

	s.write(t, "a", "a")
	want(s.prepare(t, "op3", "op1"), false, 1) // never becomes a generation
	s.write(t, "b", "b")
	second := want(s.prepare(t, "op4", "op1"), false, 1)
	upload("op4", second)
	want(s.prepare(t, "op5", "op4"), true, 0)
	want(s.prepare(t, "op6", "unknown"), false, 0)

	target := newSandbox(t)
	must(t, target.Restore(t.Context(), restoreRequest("op4", store.presignGet(t, "op1", first), store.presignGet(t, "op4", second))))
	if !target.exists("large") || !target.exists("a") || !target.exists("b") {
		t.Error("restored files are missing")
	}
	want(target.prepare(t, "op7", "op4"), true, 0)
	target.write(t, "c", "c")
	want(target.prepare(t, "op8", "op4"), false, 1)
	if target.Restore(t.Context(), restoreRequest("op9", store.presignGet(t, "missing", first))) == nil {
		t.Error("restored a missing object")
	}
	want(target.prepare(t, "op10", "op4"), false, 0)
}

func TestCheckpointNeedsQuiescence(t *testing.T) {
	s := newSandbox(t)
	release, result := s.block(t, "e1")
	_, err := s.PrepareCheckpoint(t.Context(), agentapi.PrepareRequest{OpID: "op", MaxBytes: maxBytes, MaxFiles: maxFiles})
	wantCode(t, "prepare", err, agentapi.CodeBusy)
	wantCode(t, "restore", s.Restore(t.Context(), restoreRequest("op", agentapi.DownloadLayer{})), agentapi.CodeBusy)
	release()
	<-result
	s.write(t, "file", "")
	s.prepare(t, "op", "")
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

	s.write(t, "file", "")
	s.prepare(t, "op1", "")
	want(agentapi.Status{Checkpointing: true})
	must(t, s.FinishCheckpoint(t.Context(), "op1"))
	want(agentapi.Status{})
}

func TestNewOperationDropsAbandonedCheckpoint(t *testing.T) {
	s := newSandbox(t)
	s.write(t, "file", "")
	s.prepare(t, "op1", "")
	s.prepare(t, "op2", "")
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

	p := s.prepare(t, "op2", "")
	must(t, s.CommitUpload(t.Context(), "op2", store.presignPut(t, "archive", p)))
	req := restoreRequest("op2", store.presignGet(t, "archive", p))
	req.MaxFiles = 1
	wantCode(t, "restore", s.Restore(t.Context(), req), agentapi.CodeTooLarge)
	req.MaxFiles = 2
	must(t, s.Restore(t.Context(), req))
}

func TestUploadFailuresCanBeRetried(t *testing.T) {
	s, store := newSandbox(t), newStorage(t)
	store.AcceptAnyUpload = true // and refuse to overwrite
	s.write(t, "file", "content")
	p := s.prepare(t, "op", "")
	if len(p.Chunks) < 2 {
		t.Fatalf("there are %d chunks, too few for this test", len(p.Chunks))
	}
	upload := store.presignPut(t, "archive", p)
	commit := func(last agentapi.Upload) error {
		req := agentapi.UploadRequest{Chunks: slices.Clone(upload.Chunks)}
		req.Chunks[len(req.Chunks)-1] = last
		return s.CommitUpload(t.Context(), "op", req)
	}

	wantCode(t, "too few chunks", s.CommitUpload(t.Context(), "op", agentapi.UploadRequest{Chunks: upload.Chunks[1:]}), agentapi.CodeBadRequest)
	expired, err := store.PresignPut(t.Context(), "expired", nil, 1, -time.Minute)
	must(t, err)
	wantCode(t, "rejected by storage", commit(agentapi.Upload{URL: expired.URL}), agentapi.CodeStorage)

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a redirect") }))
	defer elsewhere.Close()
	redirect := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
	defer redirect.Close()
	wantCode(t, "redirect", commit(agentapi.Upload{URL: redirect.URL}), agentapi.CodeStorage)

	err = commit(agentapi.Upload{URL: "http://127.0.0.1:1/?signature=hunter2"})
	wantCode(t, "unreachable", err, agentapi.CodeStorage)
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("the error reveals the presigned URL: %v", err)
	}
	must(t, s.CommitUpload(t.Context(), "op", upload))
	must(t, newSandbox(t).Restore(t.Context(), restoreRequest("op", store.presignGet(t, "archive", p))))
}

func TestRestoreRejectsWrongArchives(t *testing.T) {
	s, store := newSandbox(t), newStorage(t)
	s.write(t, "file", "content")
	p := s.prepare(t, "op", "")
	must(t, s.CommitUpload(t.Context(), "op", store.presignPut(t, "archive", p)))
	layer := store.presignGet(t, "archive", p)
	last := len(layer.Chunks) - 1

	garbage := []byte("not an archive")
	must(t, store.Create(t.Context(), "garbage.0", garbage))
	sum := sha256.Sum256(garbage)
	announced := &agentapi.PrepareResponse{Chunks: []agentapi.Chunk{{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(garbage))}}}

	for name, tt := range map[string]struct {
		change func(*agentapi.RestoreRequest)
		want   agentapi.ErrorCode
	}{
		// All that is wrong is what was announced.
		"wrong hash":     {func(r *agentapi.RestoreRequest) { r.Layers[0].Chunks[last].SHA256 = strings.Repeat("0", 64) }, agentapi.CodeCorrupt},
		"too short":      {func(r *agentapi.RestoreRequest) { r.Layers[0].Chunks[last].Bytes++ }, agentapi.CodeCorrupt},
		"too long":       {func(r *agentapi.RestoreRequest) { r.Layers[0].Chunks[0].Bytes-- }, agentapi.CodeCorrupt},
		"missing chunk":  {func(r *agentapi.RestoreRequest) { r.Layers[0].Chunks = r.Layers[0].Chunks[:last] }, agentapi.CodeCorrupt},
		"missing object": {func(r *agentapi.RestoreRequest) { r.Layers[0] = store.presignGet(t, "missing", announced) }, agentapi.CodeStorage},
		"not an archive": {func(r *agentapi.RestoreRequest) { r.Layers[0] = store.presignGet(t, "garbage", announced) }, agentapi.CodeCorrupt},
		"no layers":      {func(r *agentapi.RestoreRequest) { r.Layers = nil }, agentapi.CodeBadRequest},
		"no op_id":       {func(r *agentapi.RestoreRequest) { r.OpID = "" }, agentapi.CodeBadRequest},
	} {
		req := restoreRequest("op", agentapi.DownloadLayer{Chunks: slices.Clone(layer.Chunks)})
		tt.change(&req)
		wantCode(t, name, s.Restore(t.Context(), req), tt.want)
	}
	must(t, s.Restore(t.Context(), restoreRequest("op", layer)))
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
