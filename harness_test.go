package hakoniwa_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/fake"
	"github.com/illumination-k/hakoniwa/internal/proptest"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

const (
	ns = "acme"
	id = "thread-42"
)

// env is a Manager on fakes. Commands really run and archives really move over
// HTTP; only Kubernetes and the storage service are missing.
type env struct {
	*hakoniwa.Manager
	t       proptest.TB
	store   *fake.Store
	states  *objstate.Store
	runtime *fake.Runtime
	faults  *faults
	limits  hakoniwa.Limits
	// ahead is how much the clock of the Manager is ahead of the real one.
	ahead atomic.Int64
	// created has the creation time of sandboxes by UID; see clockedRuntime.
	created       sync.Map
	sweepInterval time.Duration
	shared        *hakoniwa.SharedConfig
	retention     time.Duration
}

func (e *env) now() time.Time { return time.Now().Add(time.Duration(e.ahead.Load())) }

func (e *env) advance(d time.Duration) { e.ahead.Add(int64(d)) }

func newEnv(t proptest.TB) *env {
	t.Helper()
	return newLimitedEnv(t, hakoniwa.Limits{})
}

func newLimitedEnv(t proptest.TB, limits hakoniwa.Limits) *env {
	t.Helper()
	store := fake.NewStore()
	t.Cleanup(store.Close)
	runtime := fake.NewRuntime(t.TempDir())
	t.Cleanup(func() { must(t, runtime.Close()) })
	e := &env{t: t, store: store, states: objstate.New(store), runtime: runtime, faults: &faults{}, limits: limits}
	e.restart()
	return e
}

// restart replaces the Manager by a new one without any memory.
func (e *env) restart() {
	e.t.Helper()
	m, err := hakoniwa.New(hakoniwa.Config{
		States:  faultyStates{objstate.New(faultyBucket{e.store, e.faults}), e.faults},
		Objects: faultyObjects{e.store, e.faults},
		Runtime: faultyRuntime{clockedRuntime{e.runtime, e}, e.runtime, e.faults},
		Secret:  bytes.Repeat([]byte("s"), 32),
		Writer:  "test",
		Limits:  e.limits,
		Now:     e.now,

		SweepInterval: e.sweepInterval,
		Shared:        e.shared,

		SnapshotRetention: e.retention,
	})
	must(e.t, err)
	e.Manager = m
}

func must(t proptest.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t proptest.TB, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func (e *env) create() *hakoniwa.Session {
	e.t.Helper()
	r, err := e.Ensure(e.t.Context(), ns, id, hakoniwa.EnsureRequest{})
	must(e.t, err)
	if r.Outcome != hakoniwa.OutcomeCreated || r.Session.State != hakoniwa.StateReady {
		e.t.Fatalf("Ensure = %s, %s, want created, READY", r.Outcome, r.Session.State)
	}
	return r.Session
}

func (e *env) get() *hakoniwa.Session {
	e.t.Helper()
	s, err := e.Get(e.t.Context(), ns, id)
	must(e.t, err)
	return s
}

func shell(script string) hakoniwa.ExecRequest {
	return hakoniwa.ExecRequest{Command: []string{"sh", "-c", script}}
}

// run runs a script that must succeed and returns its output.
func (e *env) run(script string) string {
	e.t.Helper()
	r, err := e.Exec(e.t.Context(), ns, id, shell(script))
	must(e.t, err)
	if r.Status != hakoniwa.ExecCompleted || *r.ExitCode != 0 {
		e.t.Fatalf("%s: %s %s %s", script, r.Status, r.Error, r.Stderr)
	}
	return string(r.Stdout)
}

func (e *env) wantOutput(script, want string) {
	e.t.Helper()
	if got := e.run(script); got != want {
		e.t.Fatalf("%s: output %q, want %q", script, got, want)
	}
}

func (e *env) checkpoint(want int64) *hakoniwa.CheckpointResult {
	e.t.Helper()
	r, err := e.Checkpoint(e.t.Context(), ns, id, hakoniwa.CheckpointRequest{})
	must(e.t, err)
	if r.Gen != want {
		e.t.Fatalf("Checkpoint = %+v, want generation %d", r, want)
	}
	return r
}

func (e *env) wantGens(want ...int64) []hakoniwa.Manifest {
	e.t.Helper()
	manifests, err := e.ListGenerations(e.t.Context(), ns, id)
	must(e.t, err)
	got := make([]int64, 0, len(manifests))
	for _, m := range manifests {
		got = append(got, m.Gen)
	}
	if !slices.Equal(got, want) {
		e.t.Fatalf("generations = %v, want %v", got, want)
	}
	return manifests
}

func (e *env) wantSandboxes(want int) {
	e.t.Helper()
	refs, err := e.runtime.ListSandboxes(e.t.Context())
	must(e.t, err)
	if len(refs) != want {
		e.t.Fatalf("there are %d sandboxes, want %d", len(refs), want)
	}
}

func (e *env) objects(contains string) int {
	e.t.Helper()
	objects, err := e.store.List(e.t.Context(), "")
	must(e.t, err)
	n := 0
	for _, o := range objects {
		if strings.Contains(o.Key, contains) {
			n++
		}
	}
	return n
}

// chunks counts the stored chunks, whether or not they are in use.
func (e *env) chunks() int {
	e.t.Helper()
	return e.objects("-op")
}

// record appends a state record behind the Manager's back.
func (e *env) record(update func(*hakoniwa.SessionRecord)) {
	e.t.Helper()
	rec, err := e.states.LoadState(e.t.Context(), ns, id)
	must(e.t, err)
	rec.Rev++
	rec.OpID = foreignOpID
	update(rec)
	must(e.t, e.states.AppendState(e.t.Context(), ns, id, rec))
}

// block runs a command until release is called. wait returns its outcome.
func (e *env) block() (release func(), wait func() error) {
	e.t.Helper()
	dir := e.t.TempDir()
	started, released := filepath.Join(dir, "started"), filepath.Join(dir, "released")
	errs := make(chan error, 1)
	m := e.Manager // the test may restart it meanwhile
	go func() {
		// It may miss released, which is soon deleted with its directory, and a
		// test that is killed does not release it. So it also ends when the
		// directory or the test process is gone.
		req := shell("touch " + started + "; until [ -e " + released + " ] || ! [ -d " + dir + " ] || ! kill -0 $PPID; do sleep 0.01; done")
		req.ExecID = "blocker"
		_, err := m.Exec(e.t.Context(), ns, id, req)
		errs <- err
	}()
	e.waitFor("the command to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	release = func() { must(e.t, os.WriteFile(released, nil, 0o600)) }
	// The command outlives its sandbox here, so end it in any case.
	e.t.Cleanup(release)
	return release, func() error { return <-errs }
}

func (e *env) waitFor(what string, done func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (e *env) waitOperation(typ hakoniwa.OperationType) {
	e.t.Helper()
	e.waitFor(string(typ), func() bool {
		s, err := e.Get(e.t.Context(), ns, id)
		return err == nil && s.CurrentOp != nil && s.CurrentOp.Type == typ
	})
}

// clockedRuntime dates sandboxes by the clock of the Manager. Otherwise every
// sandbox would look as old as that clock is ahead.
type clockedRuntime struct {
	hakoniwa.Runtime
	env *env
}

func (r clockedRuntime) CreateSandbox(ctx context.Context, spec hakoniwa.SandboxSpec) (*hakoniwa.SandboxRef, error) {
	ref, err := r.Runtime.CreateSandbox(ctx, spec)
	if err == nil {
		ref.CreatedAt = r.env.now().UTC()
		r.env.created.Store(ref.UID, ref.CreatedAt)
	}
	return ref, err
}

func (r clockedRuntime) ListSandboxes(ctx context.Context) ([]*hakoniwa.SandboxRef, error) {
	refs, err := r.Runtime.ListSandboxes(ctx)
	for _, ref := range refs {
		if created, ok := r.env.created.Load(ref.UID); ok {
			ref.CreatedAt = created.(time.Time)
		}
	}
	return refs, err
}

const foreignOpID = "op_0198c2a0-0000-7000-8000-000000000001"

// foreignManifest is what another writer would commit.
func foreignManifest(session string) *hakoniwa.Manifest {
	return &hakoniwa.Manifest{
		Namespace: ns, SessionID: session, Incarnation: "0198c2a0-0000-7000-8000-000000000002",
		Gen: 1, Epoch: 1, OpID: foreignOpID, Kind: hakoniwa.KindManual,
		Layers:    []hakoniwa.Layer{{Chunks: []hakoniwa.Chunk{{Path: hakoniwa.ChunkPath(1, foreignOpID, 0), SHA256: strings.Repeat("0", 64), Bytes: 1}}}},
		CreatedAt: time.Unix(0, 0),
	}
}
