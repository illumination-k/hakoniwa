package hakoniwa_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
)

func TestNewRejectsIncompleteConfig(t *testing.T) {
	t.Parallel()
	_, err := hakoniwa.New(hakoniwa.Config{})
	wantErr(t, err, hakoniwa.ErrInvalidArgument)
}

func TestCheckpointRestoreScenario(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file; mkdir dir; echo kept > dir/kept")
	e.checkpoint(1)
	e.run("echo two > file; rm -r dir; echo new > new")
	e.checkpoint(2)

	r, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
	must(t, err)
	if r.Session.HeadGen != 1 || r.Session.State != hakoniwa.StateReady || r.Session.CurrentOp != nil || !r.Saved.Unchanged {
		t.Errorf("Restore = %+v, %+v", r.Session, r.Saved)
	}
	e.wantOutput("cat file dir/kept; ls", "one\nkept\ndir\nfile\n")
	e.wantGens(2, 1)
	e.wantSandboxes(1)

	// Generation 2 is the newest, but not the head.
	e.restart()
	if got := e.get().HeadGen; got != 1 {
		t.Errorf("head after restart = %d, want 1", got)
	}
	e.run("echo three > file")
	e.checkpoint(3)
	latest := e.wantGens(3, 2, 1)[0]
	if latest.ParentGen != 1 || latest.Epoch != 2 || latest.Kind != hakoniwa.KindAuto || latest.Content.FileCount != 2 {
		t.Errorf("manifest = %+v", latest)
	}
	if got := e.get().HeadGen; got != 3 {
		t.Errorf("head = %d, want 3", got)
	}
}

func TestUnchangedCheckpoint(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	if r := e.checkpoint(0); !r.Unchanged {
		t.Errorf("new session: %+v", r)
	}
	e.run("echo one > file")
	if r := e.checkpoint(1); r.Unchanged {
		t.Errorf("after a change: %+v", r)
	}
	e.run("cat file")
	if r := e.checkpoint(1); !r.Unchanged {
		t.Errorf("after reading only: %+v", r)
	}
	if n := e.chunks(); n != 1 {
		t.Errorf("%d archives, want 1", n)
	}
}

func TestEmptyWorkspaceIsGenerationZero(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("touch file; rm file")
	if r := e.checkpoint(0); !r.Unchanged {
		t.Errorf("empty workspace: %+v", r)
	}
	if n := e.objects("/gens/"); n != 0 {
		t.Errorf("%d objects of generations, want none", n)
	}
	e.run("mkdir dir")
	e.checkpoint(1)
	e.run("rmdir dir")
	if r := e.checkpoint(2); r.Unchanged { // it differs from the head
		t.Errorf("emptied workspace: %+v", r)
	}
	_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 0})
	must(t, err)
	e.run("true")
	if r := e.checkpoint(0); !r.Unchanged {
		t.Errorf("after restoring nothing: %+v", r)
	}
}

func TestRestoreSavesCurrentWorkspace(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	e.run("echo unsaved > file")

	// The head is the one from before the workspace is saved.
	r, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: hakoniwa.HeadGeneration})
	must(t, err)
	if r.Saved.Gen != 2 || r.Session.HeadGen != 1 {
		t.Errorf("saved %+v, head %d", r.Saved, r.Session.HeadGen)
	}
	e.wantOutput("cat file", "one\n")
	if m := e.wantGens(2, 1)[0]; m.Kind != hakoniwa.KindPreRestore {
		t.Errorf("kind = %s", m.Kind)
	}

	_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 2})
	must(t, err)
	e.wantOutput("cat file", "unsaved\n")

	e.run("echo lost > file")
	r, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 0, DiscardCurrent: true})
	must(t, err)
	if r.Saved != nil || r.Session.HeadGen != 0 {
		t.Errorf("saved %+v, head %d", r.Saved, r.Session.HeadGen)
	}
	e.wantOutput("ls", "")
	e.wantGens(2, 1)
	e.run("echo x > x")
	e.checkpoint(3)

	_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 9})
	wantErr(t, err, hakoniwa.ErrGenerationNotFound)
}

func TestRestoreStopsIfSavingFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	e.run("echo unsaved > file")
	e.faults.fail(callPresignPut, false)
	_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
	wantErr(t, err, errInjected)
	if s := e.get(); s.LastCheckpointErr == nil || s.LastOp.Status != hakoniwa.OpFailed {
		t.Errorf("session = %+v", s)
	}
	e.wantOutput("cat file", "unsaved\n")
}

func TestSecretsAreMissingAfterRestore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo x | tee .env .env.example tls.key cacert.pem; mkdir .aws; echo x > .aws/credentials")
	e.checkpoint(1)
	_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
	must(t, err)
	e.wantOutput("find . -type f | sort", "./.env.example\n./cacert.pem\n")
}

func TestDestroyAndReattach(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	created := e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	e.run("echo unsaved > file")
	must(t, e.Destroy(t.Context(), ns, id, time.Hour))
	e.wantSandboxes(0)
	s := e.get()
	if s.State != hakoniwa.StateDestroyed || s.RetainUntil == nil || time.Until(*s.RetainUntil) > time.Hour {
		t.Errorf("session = %+v", s)
	}
	must(t, e.Destroy(t.Context(), ns, id, 2*time.Hour)) // repeating is fine
	if got := e.get().RetainUntil; !got.Equal(*s.RetainUntil) {
		t.Errorf("RetainUntil changed from %v to %v", s.RetainUntil, got)
	}

	for range 2 {
		_, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{})
		wantErr(t, err, hakoniwa.ErrSessionDestroyed)
		e.restart()
	}
	r, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{Reattach: true})
	must(t, err)
	if r.Outcome != hakoniwa.OutcomeReattached || r.Session.Incarnation != created.Incarnation || r.Session.RetainUntil != nil {
		t.Errorf("Ensure = %s, %+v", r.Outcome, r.Session)
	}
	e.wantOutput("cat file", "one\n")
}

func TestDestroyWithoutRetentionDeletesEverything(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	created := e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	must(t, e.Destroy(t.Context(), ns, id, time.Hour))
	must(t, e.Destroy(t.Context(), ns, id, 0))
	if n := e.objects(""); n != 0 {
		t.Errorf("%d objects are left", n)
	}
	_, err := e.Get(t.Context(), ns, id)
	wantErr(t, err, hakoniwa.ErrNotFound)
	wantErr(t, e.Destroy(t.Context(), ns, id, 0), hakoniwa.ErrNotFound)
	if again := e.create(); again.Incarnation == created.Incarnation || again.HeadGen != 0 {
		t.Errorf("recreated as %+v", again)
	}
	wantErr(t, e.Destroy(t.Context(), ns, id, -1), hakoniwa.ErrInvalidArgument)
	wantErr(t, e.Destroy(t.Context(), ns, id, hakoniwa.MaxRetention+1), hakoniwa.ErrInvalidArgument)
}

func TestDestroyStopsExec(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	_, wait := e.block()
	must(t, e.Destroy(t.Context(), ns, id, time.Hour))
	wantErr(t, wait(), hakoniwa.ErrSessionDestroyed)
	e.wantSandboxes(0)
}

func TestEnsureSettings(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ensure := func(req hakoniwa.EnsureRequest) (*hakoniwa.EnsureResult, error) {
		return e.Ensure(t.Context(), ns, id, req)
	}
	spec := hakoniwa.SessionSpec{Env: map[string]string{"GREETING": "hello"}}
	_, err := ensure(hakoniwa.EnsureRequest{Spec: spec, Labels: map[string]string{"team": "x"}})
	must(t, err)
	e.wantOutput("echo $GREETING", "hello\n")
	_, err = ensure(hakoniwa.EnsureRequest{})
	wantErr(t, err, hakoniwa.ErrSpecConflict)
	_, err = ensure(hakoniwa.EnsureRequest{Spec: spec, IdleTimeoutSeconds: 1})
	wantErr(t, err, hakoniwa.ErrInvalidArgument)

	// Settings can change even while an operation is in progress.
	release, wait := e.block()
	r, err := ensure(hakoniwa.EnsureRequest{Spec: spec, IdleTimeoutSeconds: 600})
	must(t, err)
	if r.Outcome != hakoniwa.OutcomeUnchanged || r.Session.IdleTimeoutSeconds != 600 || r.Session.Labels["team"] != "x" {
		t.Errorf("Ensure = %s, %+v", r.Outcome, r.Session)
	}
	release()
	must(t, wait())

	// Nothing is written if nothing changes.
	before := e.objects("/state/")
	first := e.get().IdleDeadline
	r, err = ensure(hakoniwa.EnsureRequest{Spec: spec, IdleTimeoutSeconds: 600, Labels: map[string]string{"team": "x"}})
	must(t, err)
	if got := e.objects("/state/"); got != before {
		t.Errorf("%d state records, want %d", got, before)
	}
	if !r.Session.IdleDeadline.After(*first) {
		t.Error("Ensure did not extend the idle deadline")
	}
	e.restart()
	if s := e.get(); s.IdleTimeoutSeconds != 600 || s.Labels["team"] != "x" {
		t.Errorf("after restart: %+v", s)
	}
}

func TestConcurrentEnsureStartsOneSandbox(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	e.wantSandboxes(1)
	rec, err := e.states.LoadState(t.Context(), ns, id)
	must(t, err)
	if rec.EpochIssued != 1 {
		t.Errorf("%d epochs were used", rec.EpochIssued)
	}
}

func TestExec(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	req := shell("echo ran >> log; cat; exit 3")
	req.ExecID, req.Stdin = "e1", []byte("in")
	for range 2 {
		r, err := e.Exec(t.Context(), ns, id, req)
		must(t, err)
		if *r.ExitCode != 3 || string(r.Stdout) != "in" {
			t.Errorf("result = %+v", r)
		}
	}
	e.wantOutput("cat log", "ran\n")
	r, err := e.GetExec(t.Context(), ns, id, "e1")
	must(t, err)
	if r.Status != hakoniwa.ExecCompleted {
		t.Errorf("status = %s", r.Status)
	}
	_, err = e.GetExec(t.Context(), ns, id, "e2")
	wantErr(t, err, hakoniwa.ErrExecNotFound)
	_, err = e.Exec(t.Context(), ns, id, hakoniwa.ExecRequest{})
	wantErr(t, err, hakoniwa.ErrInvalidArgument)
}

func TestCancelExec(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	_, wait := e.block()
	r, err := e.CancelExec(t.Context(), ns, id, "blocker")
	must(t, err)
	if r.Status != hakoniwa.ExecCanceled {
		t.Errorf("status = %s", r.Status)
	}
	e.run("echo free") // at once
	must(t, wait())
	_, err = e.CancelExec(t.Context(), ns, id, "unknown")
	wantErr(t, err, hakoniwa.ErrExecNotFound)
	_, err = e.CancelExec(t.Context(), ns, id, "a/b")
	wantErr(t, err, hakoniwa.ErrInvalidArgument)
}

func TestExecRefusesWhatCannotRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	many := map[string]string{}
	for i := range 257 {
		many[fmt.Sprint("N", i)] = ""
	}
	for name, change := range map[string]func(*hakoniwa.ExecRequest){
		"empty name":   func(r *hakoniwa.ExecRequest) { r.Env = map[string]string{"": "x"} },
		"name with =":  func(r *hakoniwa.ExecRequest) { r.Env = map[string]string{"A=B": "x"} },
		"NUL in name":  func(r *hakoniwa.ExecRequest) { r.Env = map[string]string{"A\x00": "x"} },
		"NUL in value": func(r *hakoniwa.ExecRequest) { r.Env = map[string]string{"A": "x\x00"} },
		"too many":     func(r *hakoniwa.ExecRequest) { r.Env = many },
		"too large":    func(r *hakoniwa.ExecRequest) { r.Env = map[string]string{"A": strings.Repeat("x", 32<<10)} },
		"NUL in cwd":   func(r *hakoniwa.ExecRequest) { r.Cwd = "a\x00b" },
	} {
		req := shell("true")
		change(&req)
		if _, err := e.Exec(t.Context(), ns, id, req); !errors.Is(err, hakoniwa.ErrInvalidArgument) {
			t.Errorf("%s: error = %v, want ErrInvalidArgument", name, err)
		}
	}
	req := shell("echo $HK_OWN")
	req.Env = map[string]string{"HK_OWN": "allowed"}
	r, err := e.Exec(t.Context(), ns, id, req)
	must(t, err)
	if string(r.Stdout) != "allowed\n" {
		t.Errorf("result = %+v", r)
	}
}

func TestOperationOutlivesItsCaller(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	release, wait := e.block()
	same := shell("unused, as the ID decides")
	same.ExecID = "blocker"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := e.Exec(ctx, ns, id, same)
	wantErr(t, err, context.Canceled)
	r, err := e.GetExec(t.Context(), ns, id, "blocker")
	must(t, err)
	if r.Status != hakoniwa.ExecRunning {
		t.Errorf("status = %s", r.Status)
	}
	release()
	must(t, wait())

	// The caller that started it may leave just as well.
	block := make(chan struct{})
	e.faults.hook(callCommit, func() { <-block })
	e.run("echo one > file")
	ctx, cancel = context.WithCancel(t.Context())
	errs := make(chan error, 1)
	go func() {
		_, err := e.Checkpoint(ctx, ns, id, hakoniwa.CheckpointRequest{})
		errs <- err
	}()
	e.waitFor("the archive", func() bool { return e.chunks() == 1 })
	cancel()
	wantErr(t, <-errs, context.Canceled)
	close(block)
	e.waitFor("the checkpoint", func() bool { return e.get().CurrentOp == nil })
	if s := e.get(); s.HeadGen != 1 || s.LastOp.Status != hakoniwa.OpSucceeded {
		t.Errorf("session = %+v", s)
	}
}

// large is a command whose file is too large to be stored again for every small
// change.
const large = "head -c 3000000 /dev/urandom > large; "

// wantLayers checks how many layers a generation has, and how many of them are
// those of another one.
func wantLayers(t *testing.T, m, other hakoniwa.Manifest, want, shared int) {
	t.Helper()
	got := 0
	for got < min(len(m.Layers), len(other.Layers)) && slices.Equal(m.Layers[got].Chunks, other.Layers[got].Chunks) {
		got++
	}
	if len(m.Layers) != want || got != shared {
		t.Errorf("generation %d has %d layers, %d of them from %d, want %d and %d", m.Gen, len(m.Layers), got, other.Gen, want, shared)
	}
}

func TestCheckpointStoresChangesOnly(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t, hakoniwa.Limits{Generations: 2})
	e.runtime.ChunkBytes = 1_000_000
	e.create()
	e.run(large + "echo one > file")
	e.checkpoint(1)
	before := e.chunks()
	if before != 4 {
		t.Errorf("%d chunks, want 4", before)
	}

	// What the agent knows about the workspace survives a restart...
	e.restart()
	e.run("echo two > file")
	e.checkpoint(2)
	gens := e.wantGens(2, 1)
	wantLayers(t, gens[0], gens[1], 2, 1)
	if n := e.chunks(); n != before+1 {
		t.Errorf("%d chunks, want one more than %d", n, before)
	}
	if gens[0].Bytes() <= gens[1].Bytes() {
		t.Errorf("generation 2 has %d bytes, want more than the %d it shares", gens[0].Bytes(), gens[1].Bytes())
	}

	// ...a checkpoint that failed, and one whose response was lost.
	e.run("echo lost > other")
	e.faults.fail(callHead, false)
	_, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
	wantErr(t, err, errInjected)
	e.run("echo three > file")
	e.faults.fail(callCommit, true)
	_, err = e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
	wantErr(t, err, errInjected)
	e.run("echo four > file")
	if r := e.checkpoint(4); !slices.Equal(r.Evicted, []int64{1, 2}) {
		t.Errorf("evicted %v, want 1 and 2", r.Evicted)
	}
	gens = e.wantGens(4, 3)
	wantLayers(t, gens[0], gens[1], 2, 1)

	// The layer that the evicted generations had, too, is still there. A restored
	// sandbox goes on from it.
	_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 3})
	must(t, err)
	e.wantOutput("cat file other; wc -c < large | tr -d ' '", "three\nlost\n3000000\n")
	e.run("rm other")
	e.checkpoint(5)
	gens = e.wantGens(5, 4)
	wantLayers(t, gens[0], gens[1], 2, 1)
	_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 5})
	must(t, err)
	e.wantOutput("ls", "file\nlarge\n")

	must(t, e.Destroy(t.Context(), ns, id, 0))
	if n := e.objects(""); n != 0 {
		t.Errorf("%d objects are left", n)
	}
}

// What generations share counts once, and deleting one of them does not free it.
func TestEvictionCountsSharedLayersOnce(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t, hakoniwa.Limits{GenerationBytes: 3_450_000})
	e.create()
	e.run(large)
	e.checkpoint(1)
	change := func(gen int64) []int64 {
		t.Helper()
		// Always replaces the layer above the large one.
		e.run("head -c 100000 /dev/urandom > file")
		return e.checkpoint(gen).Evicted
	}
	for gen := int64(2); gen <= 5; gen++ {
		if got := change(gen); got != nil {
			t.Errorf("generation %d: evicted %v, want none", gen, got)
		}
	}
	if got := change(6); !slices.Equal(got, []int64{2}) {
		t.Errorf("evicted %v, want 2, as 1 would free nothing", got)
	}
	// Once 2 to 6 are gone, 1 is the only one with the large layer.
	e.run(large + "rm file")
	if got := e.checkpoint(7).Evicted; !slices.Equal(got, []int64{3, 4, 5, 6, 1}) {
		t.Errorf("evicted %v, want 3 to 6 and then 1", got)
	}
}

// Otherwise the head alone would exceed the limit, and all others go in vain.
func TestGenerationThatExceedsLimitIsRefused(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t, hakoniwa.Limits{GenerationBytes: 3_450_000})
	e.create()
	save := func(script string) (*hakoniwa.CheckpointResult, error) {
		t.Helper()
		e.run(script)
		return e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{Label: "keep"})
	}
	_, err := save(large)
	must(t, err)
	_, err = save("head -c 100000 /dev/urandom > file")
	must(t, err)
	before := e.chunks()
	// The new layer would fit, but not together with the one below.
	_, err = save("head -c 600000 /dev/urandom > file")
	wantErr(t, err, hakoniwa.ErrQuotaExceeded)
	e.wantGens(2, 1)
	if n := e.chunks(); n != before {
		t.Errorf("%d chunks, want still %d", n, before)
	}
	for gen := int64(3); gen <= 8; gen++ {
		e.run("head -c 100000 /dev/urandom > file")
		e.checkpoint(gen)
	}
	e.wantGens(8, 7, 6, 2, 1)
}

func TestEviction(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t, hakoniwa.Limits{Generations: 3})
	e.create()
	change := func(label string) []int64 {
		t.Helper()
		e.run("echo x >> file")
		r, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{Label: label})
		must(t, err)
		return r.Evicted
	}
	change("keep") // 1
	change("")     // 2
	change("")     // 3
	if got := change(""); !slices.Equal(got, []int64{2}) {
		t.Errorf("evicted %v, want the oldest without a label", got)
	}
	e.wantGens(4, 3, 1)

	// Saving the workspace must not evict what is about to be restored.
	e.run("echo unsaved >> file")
	r, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 3})
	must(t, err)
	if r.Saved.Gen != 5 || !slices.Equal(r.Saved.Evicted, []int64{4}) {
		t.Errorf("saved %+v, want 5 in place of 4", r.Saved)
	}
	e.wantGens(5, 3, 1)
	e.wantOutput("wc -l < file | tr -d ' '", "3\n")
	if got := change("also kept"); !slices.Equal(got, []int64{3}) { // 6
		t.Errorf("evicted %v, want 3", got)
	}
	e.wantGens(6, 5, 1)
	if n := e.chunks(); n != 3 {
		t.Errorf("%d archives, want 3", n)
	}
	_, err = e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{Label: strings.Repeat("あ", 65)})
	wantErr(t, err, hakoniwa.ErrInvalidArgument)
}

func TestEvictionByBytesAndItsFailures(t *testing.T) {
	t.Parallel()
	// Random content does not compress, so each archive is a bit over 100 kB.
	e := newLimitedEnv(t, hakoniwa.Limits{GenerationBytes: 250_000})
	e.create()
	change := func(want int64) *hakoniwa.CheckpointResult {
		t.Helper()
		e.run("head -c 100000 /dev/urandom > file")
		return e.checkpoint(want)
	}
	change(1)
	change(2)
	e.faults.fail(callDeleteGen, false)
	if r := change(3); r.Evicted != nil { // committed all the same
		t.Errorf("evicted %v despite the fault", r.Evicted)
	}
	e.wantGens(3, 2, 1)
	if r := change(4); !slices.Equal(r.Evicted, []int64{1, 2}) {
		t.Errorf("evicted %v, want 1 and 2", r.Evicted)
	}
	// A generation whose archive cannot be deleted is gone nevertheless.
	e.faults.fail(callDeleteChunk, false)
	change(5)
	e.wantGens(5, 4)
	if n := e.chunks(); n != 3 {
		t.Errorf("%d archives, want 3", n)
	}

	e.run("head -c 300000 /dev/urandom > file")
	_, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
	wantErr(t, err, hakoniwa.ErrQuotaExceeded)
}

func TestWorkspaceLimit(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t, hakoniwa.Limits{WorkspaceBytes: 10_000})
	e.create()
	e.run("head -c 20000 /dev/zero > file")
	_, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
	wantErr(t, err, hakoniwa.ErrQuotaExceeded)
	if e.get().LastCheckpointErr == nil {
		t.Error("LastCheckpointErr is not set")
	}
	e.run("rm file; touch small")
	e.checkpoint(1)
	if got := e.get().LastCheckpointErr; got != nil {
		t.Errorf("LastCheckpointErr = %v after a success", got)
	}
}

func TestWorkspaceFilesLimit(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t, hakoniwa.Limits{WorkspaceFiles: 2})
	e.create()
	e.run("touch a b c")
	_, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
	wantErr(t, err, hakoniwa.ErrQuotaExceeded)
	e.run("rm c")
	e.checkpoint(1)
}

func TestCorruptGeneration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.runtime.ChunkBytes = 50
	e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	m := e.wantGens(1)[0]
	chunks := m.Layers[0].Chunks
	if len(chunks) < 2 {
		t.Fatalf("there are %d chunks, too few for this test", len(chunks))
	}
	e.damage(chunks[len(chunks)-1])
	_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
	wantErr(t, err, hakoniwa.ErrGenerationCorrupt)
	e.wantOutput("cat file", "one\n")
	e.wantSandboxes(1)
}

// damage replaces a chunk by something else of the same size.
func (e *env) damage(chunk hakoniwa.Chunk) {
	e.t.Helper()
	key := hakoniwa.SessionPrefix(ns, id) + chunk.Path
	must(e.t, errors.Join(
		e.store.Delete(e.t.Context(), key),
		e.store.Create(e.t.Context(), key, make([]byte, chunk.Bytes)),
	))
}

// The workspace is still there when a generation turns out to be corrupt. The next
// checkpoint must save it without what may be damaged.
func TestCheckpointAfterCorruptGenerationIsFull(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{"unchanged": "", "changed": "echo three > file", "emptied": "rm *"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.store.AcceptAnyUpload = true // like Azure
			restore := func(gen int64) error {
				_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: gen})
				return err
			}
			e.create()
			e.run(large + "echo one > file")
			e.checkpoint(1)
			e.run("echo two > file")
			e.checkpoint(2)
			gens := e.wantGens(2, 1)
			wantLayers(t, gens[0], gens[1], 2, 1)
			e.damage(gens[1].Layers[0].Chunks[0])
			wantErr(t, restore(1), hakoniwa.ErrGenerationCorrupt)

			if change != "" {
				e.run(change)
			}
			want := e.run("cksum * 2> /dev/null || true")
			// It stays that way until a checkpoint succeeds.
			e.faults.fail(callHead, false)
			_, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
			wantErr(t, err, errInjected)
			if r := e.checkpoint(3); r.Unchanged {
				t.Errorf("checkpoint = %+v, want a new generation", r)
			}
			gens = e.wantGens(3, 2, 1)
			wantLayers(t, gens[0], gens[1], 1, 0)

			// The head has nothing of generation 1 any more, so this is no reason to
			// save it again.
			wantErr(t, restore(1), hakoniwa.ErrGenerationCorrupt)
			if r := e.checkpoint(3); !r.Unchanged {
				t.Errorf("checkpoint = %+v, want none", r)
			}
			must(t, restore(3))
			e.wantOutput("cksum * 2> /dev/null || true", want)
			if name != "emptied" {
				e.run("echo four > file")
				e.checkpoint(4)
				gens = e.wantGens(4, 3, 2, 1)
				wantLayers(t, gens[0], gens[1], 2, 1)
			}
		})
	}
}

func TestList(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, other := range []string{"c", "a", "b"} {
		_, err := e.Ensure(t.Context(), ns, other, hakoniwa.EnsureRequest{})
		must(t, err)
	}
	must(t, e.Destroy(t.Context(), ns, "b", time.Hour))
	e.restart()
	_, rebuildingErr := e.List(t.Context(), ns, "")
	wantErr(t, rebuildingErr, hakoniwa.ErrRebuilding)
	e.Sweep(t.Context())
	for state, want := range map[hakoniwa.State]string{
		"":                      "a b c",
		hakoniwa.StateReady:     "a c",
		hakoniwa.StateDestroyed: "b",
		hakoniwa.StateSuspended: "",
	} {
		sessions, err := e.List(t.Context(), ns, state)
		must(t, err)
		got := make([]string, 0, len(sessions))
		for _, s := range sessions {
			got = append(got, s.ID)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("state %q: %q, want %q", state, got, want)
		}
	}
	if sessions, err := e.List(t.Context(), "other", ""); err != nil || len(sessions) != 0 {
		t.Errorf("other namespace: %v, %v", sessions, err)
	}
	_, err := e.List(t.Context(), "Not valid", "")
	wantErr(t, err, hakoniwa.ErrInvalidID)
	_, err = e.Get(t.Context(), ns, "..")
	wantErr(t, err, hakoniwa.ErrInvalidID)
}

func TestRunEndsWithItsContext(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	must(t, e.Run(ctx))
}
