package hakoniwa_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
)

// sweep does one round and waits for the operation it may have started.
func (e *env) sweep() *hakoniwa.Session {
	e.t.Helper()
	e.Sweep(e.t.Context())
	e.waitFor("the sweep", func() bool { return e.get().CurrentOp == nil })
	return e.get()
}

func (e *env) wantSuspended(s *hakoniwa.Session, reason string, clean bool) {
	e.t.Helper()
	if s.State != hakoniwa.StateSuspended || s.Reason != reason || *s.Clean != clean {
		e.t.Fatalf("state %s, reason %s, clean %v, last operation %+v; want SUSPENDED, %s, %t", s.State, s.Reason, s.Clean, s.LastOp, reason, clean)
	}
	rec, err := e.states.LoadState(e.t.Context(), ns, id)
	must(e.t, err)
	if rec.Phase != hakoniwa.PhaseSuspended || rec.Reason != reason || *rec.Clean != clean || rec.SuspendedAt == nil {
		e.t.Fatalf("record = %+v", rec)
	}
}

// loseSandbox deletes the only sandbox behind the Manager's back.
func (e *env) loseSandbox() {
	e.t.Helper()
	refs, err := e.runtime.ListSandboxes(e.t.Context())
	must(e.t, err)
	if len(refs) != 1 {
		e.t.Fatalf("there are %d sandboxes", len(refs))
	}
	must(e.t, e.runtime.DeleteSandbox(e.t.Context(), refs[0]))
}

func TestIdleSessionIsSuspended(t *testing.T) {
	t.Parallel()
	for _, dirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("dirty=%t", dirty), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.create()
			e.run("echo one > file")
			e.checkpoint(1)
			want := []int64{1}
			if dirty {
				e.run("echo two >> file")
				want = []int64{2, 1}
			}
			e.advance(29 * time.Minute)
			if s := e.sweep(); s.State != hakoniwa.StateReady {
				t.Fatalf("suspended too early: %+v", s)
			}
			e.advance(2 * time.Minute)
			e.wantSuspended(e.sweep(), hakoniwa.ReasonIdle, true)
			e.wantSandboxes(0)
			e.wantGens(want...)
			r, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{})
			must(t, err)
			if r.Outcome != hakoniwa.OutcomeResumed {
				t.Errorf("outcome = %s", r.Outcome)
			}
			if got := strings.Contains(e.run("cat file"), "two"); got != dirty {
				t.Errorf("has the later change: %t, want %t", got, dirty)
			}
		})
	}
}

func TestUseKeepsSessionFromBeingIdle(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.advance(20 * time.Minute)
	e.ensure(id)
	e.advance(20 * time.Minute)
	if s := e.sweep(); s.State != hakoniwa.StateReady {
		t.Errorf("session = %+v", s)
	}
	release, wait := e.block()
	e.advance(40 * time.Minute)
	e.Sweep(t.Context())
	release()
	must(t, wait())
	// The idle time starts at the end of the command.
	if s := e.sweep(); s.State != hakoniwa.StateReady {
		t.Errorf("session = %+v", s)
	}
}

func TestSandboxStaysIfSavingFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.advance(31 * time.Minute)
	e.faults.fail(callPresignPut, false)
	if s := e.sweep(); s.State != hakoniwa.StateReady || s.LastCheckpointErr == nil || s.LastOp.Type != hakoniwa.OpSuspend {
		t.Fatalf("session = %+v", s)
	}
	// It is not tried again at once.
	e.faults.hook(callPresignPut, func() { t.Error("tried again too early") })
	e.advance(4 * time.Minute)
	e.sweep()
	e.faults.hook(callPresignPut, func() {})
	e.advance(2 * time.Minute)
	e.wantSuspended(e.sweep(), hakoniwa.ReasonIdle, true)
	e.wantGens(1)
}

func TestSandboxLifetime(t *testing.T) {
	t.Parallel()
	for _, saved := range []bool{true, false} {
		t.Run(fmt.Sprintf("saved=%t", saved), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			if deadline := e.create().SandboxDeadline; deadline == nil || time.Until(*deadline).Round(time.Hour) != 24*time.Hour {
				t.Errorf("deadline = %v, want it in 24 h", deadline)
			}
			e.advance(24*time.Hour + time.Minute)
			e.run("echo one > file") // in use, so not idle
			if !saved {
				e.faults.fail(callPresignPut, false)
			}
			e.wantSuspended(e.sweep(), hakoniwa.ReasonExpired, saved)
			e.wantSandboxes(0)
		})
	}
}

// Ensure must not call a session ready that is about to be suspended.
func TestEnsureWaitsForSuspension(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.advance(31 * time.Minute)
	block := make(chan struct{})
	e.faults.hook(callCommit, func() { <-block })
	e.Sweep(t.Context())
	e.waitOperation(hakoniwa.OpSuspend)
	time.AfterFunc(50*time.Millisecond, func() { close(block) })
	r, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{})
	must(t, err)
	if r.Outcome != hakoniwa.OutcomeResumed {
		t.Errorf("outcome = %s", r.Outcome)
	}
	e.wantOutput("cat file", "one\n")
}

func TestLostSandboxIsNoticed(t *testing.T) {
	t.Parallel()
	for _, dirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("dirty=%t", dirty), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.create()
			e.run("echo one > file")
			e.checkpoint(1)
			if dirty {
				e.run("echo lost > file")
			}
			e.sweep()
			e.loseSandbox()
			e.wantSuspended(e.sweep(), hakoniwa.ReasonPodLost, !dirty)
			_, err := e.Exec(t.Context(), ns, id, shell("true"))
			wantErr(t, err, hakoniwa.ErrSessionSuspended)
			_, err = e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{})
			if dirty {
				wantErr(t, err, hakoniwa.ErrRollbackRequired)
				_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: hakoniwa.HeadGeneration})
			}
			must(t, err)
			e.wantOutput("cat file", "one\n")
		})
	}
}

// An exec whose sandbox disappeared without closing the connection must not
// block the session until its timeout.
func TestLostSandboxEndsExec(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	_, wait := e.block()
	e.faults.hide.Store(true)
	e.Sweep(t.Context())
	e.faults.hide.Store(false)
	wantErr(t, wait(), hakoniwa.ErrSandboxUnavailable)
	e.wantSuspended(e.get(), hakoniwa.ReasonPodLost, false)
}

func TestStraySandboxIsDeletedBySweep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.faults.fail(callDelete, false)
	_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 0})
	must(t, err)
	e.addSandbox(ns, "no-record", 1)
	e.wantSandboxes(3)
	e.sweep()
	e.wantNames(podName(id, 2), podName("no-record", 1))
	e.advance(10 * time.Minute)
	e.sweep()
	e.wantNames(podName(id, 2))
}

func TestExpiredSessionIsPurged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	must(t, e.Destroy(t.Context(), ns, id, 2*time.Hour))
	e.restart() // nothing has to be in memory
	e.advance(119 * time.Minute)
	e.Collect(t.Context())
	e.wantGens(1)

	e.advance(2 * time.Minute)
	e.faults.fail(callDeleteSession, false)
	e.Collect(t.Context())
	if got := e.get().State; got != hakoniwa.StatePurging {
		t.Errorf("state = %s, want PURGING after an interruption", got)
	}
	e.restart()
	e.Collect(t.Context())
	if n := e.objects(""); n != 0 {
		t.Errorf("%d objects are left", n)
	}
	_, err := e.Get(t.Context(), ns, id)
	wantErr(t, err, hakoniwa.ErrNotFound)
}

func TestOldRevisionsAreDeleted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	before := e.objects("/state/")
	if before < 2 {
		t.Fatalf("%d state records, too few for this test", before)
	}
	e.advance(23 * time.Hour)
	e.Collect(t.Context())
	if got := e.objects("/state/"); got != before {
		t.Errorf("%d state records, want all %d", got, before)
	}
	e.advance(2 * time.Hour)
	e.Collect(t.Context())
	if got := e.objects("/state/"); got != 1 {
		t.Errorf("%d state records, want the latest", got)
	}
	e.restart()
	e.wantOutput("echo works", "works\n")
}

func TestUnusedArchivesAreDeleted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	e.run("echo two > file")
	e.checkpoint(2)
	create := func(session, path string) {
		must(t, e.store.Create(t.Context(), hakoniwa.SessionPrefix(ns, session)+path, []byte("x")))
	}
	create(id, hakoniwa.ChunkPath(3, "op-abandoned", 0))
	create(id, "gens/unknown")
	create("no-record", hakoniwa.ChunkPath(1, "op-late", 0))
	create("damaged", hakoniwa.ChunkPath(1, foreignOpID, 0))
	must(t, e.states.CommitGeneration(t.Context(), ns, "damaged", foreignManifest("damaged")))

	e.advance(24*time.Hour - time.Minute)
	e.Collect(t.Context())
	if got := e.chunks(); got != 5 {
		t.Errorf("%d archives, want all 5", got)
	}
	e.advance(2 * time.Minute)
	e.Collect(t.Context())
	if e.objects("op-abandoned") != 0 || e.objects("op-late") != 0 {
		t.Error("unused archives are left")
	}
	if got := e.chunks(); got != 3 || e.objects("gens/unknown") != 1 {
		t.Errorf("%d archives, want 3, and what is unknown", got)
	}
	_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
	must(t, err)
	e.wantOutput("cat file", "one\n")
}

// The session is in use while its garbage is collected, and the clock makes the
// new archive look old at once.
func TestCollectKeepsNewGenerations(t *testing.T) {
	t.Parallel()
	t.Run("committed meanwhile", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.create()
		e.run("echo one > file")
		e.faults.hook(callList, func() {
			e.faults.hook(callList, func() {})
			e.checkpoint(1)
			e.advance(25 * time.Hour)
		})
		e.Collect(t.Context())
		e.wantGens(1)
		_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
		must(t, err)
		e.wantOutput("cat file", "one\n")
	})
	t.Run("being committed", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.create()
		e.run("echo one > file")
		block, done := make(chan struct{}), make(chan error, 1)
		e.faults.hook(callList, func() {
			e.faults.hook(callCommit, func() { <-block })
			go func() {
				_, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
				done <- err
			}()
			e.waitFor("the archive", func() bool { return e.chunks() == 1 })
			e.advance(25 * time.Hour)
		})
		// Collecting waits for a write that is on its way.
		collected := make(chan struct{})
		go func() {
			e.Collect(t.Context())
			close(collected)
		}()
		e.waitFor("the archive to look old", func() bool { return e.ahead.Load() > 0 })
		time.Sleep(50 * time.Millisecond)
		close(block)
		must(t, <-done)
		<-collected
		_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
		must(t, err)
		e.wantOutput("cat file", "one\n")
	})
}

func TestRunRepeats(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sweepInterval = time.Millisecond
	e.restart()
	e.create()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	e.waitFor("the rebuild", func() bool {
		_, err := e.List(t.Context(), ns, "")
		return err == nil
	})
	e.advance(31 * time.Minute)
	e.waitFor("the idle session to be suspended", func() bool { return e.get().State == hakoniwa.StateSuspended })
	cancel()
	must(t, <-done)
}

func TestSandboxLimit(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t, hakoniwa.Limits{Sandboxes: 2})
	e.create()
	e.ensure("second")
	create := func(namespace, id string, reattach bool) error {
		_, err := e.Ensure(t.Context(), namespace, id, hakoniwa.EnsureRequest{Reattach: reattach})
		return err
	}
	err := create(ns, "third", false)
	wantErr(t, err, hakoniwa.ErrTooManySandboxes)
	wantErr(t, err, hakoniwa.ErrQuotaExceeded)
	_, err = e.Get(t.Context(), ns, "third")
	wantErr(t, err, hakoniwa.ErrNotFound)
	must(t, create("other", "third", false)) // each namespace has its own

	// Existing sessions go on, and replacing a sandbox does not count twice.
	must(t, create(ns, id, false))
	_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 0})
	must(t, err)
	e.advance(31 * time.Minute)
	e.ensure("second")
	e.wantSuspended(e.sweep(), hakoniwa.ReasonIdle, true)
	must(t, create(ns, "third", false))

	// Suspended sessions need a free place again.
	err = create(ns, id, false)
	wantErr(t, err, hakoniwa.ErrTooManySandboxes)
	if e, ok := errors.AsType[*hakoniwa.TooManySandboxesError](err); !ok || e.Limit != 2 || e.Current != 2 {
		t.Errorf("error = %+v, want 2 of 2", e)
	}
	_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: hakoniwa.HeadGeneration})
	wantErr(t, err, hakoniwa.ErrTooManySandboxes)
	e.wantSuspended(e.get(), hakoniwa.ReasonIdle, true)
	must(t, e.Destroy(t.Context(), ns, "third", time.Hour))
	must(t, create(ns, id, false))
	wantErr(t, create(ns, "third", true), hakoniwa.ErrTooManySandboxes)
	must(t, e.Destroy(t.Context(), ns, "second", time.Hour))
	must(t, create(ns, "third", true))
}

func TestSandboxLimitHoldsForConcurrentCalls(t *testing.T) {
	t.Parallel()
	const limit, calls = 3, 10
	e := newLimitedEnv(t, hakoniwa.Limits{Sandboxes: limit})
	errs := make(chan error, calls)
	for i := range calls {
		go func() {
			_, err := e.Ensure(t.Context(), ns, fmt.Sprint("s", i), hakoniwa.EnsureRequest{})
			errs <- err
		}()
	}
	refused := 0
	for range calls {
		if err := <-errs; errors.Is(err, hakoniwa.ErrTooManySandboxes) {
			refused++
		} else {
			must(t, err)
		}
	}
	if refused != calls-limit {
		t.Errorf("%d calls were refused, want %d", refused, calls-limit)
	}
	e.wantSandboxes(limit)
}

func TestEnvironmentAndLabelLimits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	entries := func(n int) map[string]string {
		m := map[string]string{}
		for i := range n {
			m[fmt.Sprint("N", i)] = ""
		}
		return m
	}
	for name, req := range map[string]hakoniwa.EnsureRequest{
		"env count":   {Spec: hakoniwa.SessionSpec{Env: entries(257)}},
		"env bytes":   {Spec: hakoniwa.SessionSpec{Env: map[string]string{"A": strings.Repeat("x", 32<<10)}}},
		"label count": {Labels: entries(17)},
		"label bytes": {Labels: map[string]string{"A": strings.Repeat("x", 4<<10)}},
	} {
		if _, err := e.Ensure(t.Context(), ns, id, req); !errors.Is(err, hakoniwa.ErrInvalidArgument) {
			t.Errorf("%s: error = %v, want ErrInvalidArgument", name, err)
		}
	}
	env := entries(255)
	env["A"] = strings.Repeat("x", 20<<10)
	_, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{
		Spec:   hakoniwa.SessionSpec{Env: env},
		Labels: map[string]string{"A": strings.Repeat("x", 4<<10-1)},
	})
	must(t, err)
}

// Whatever stops the sandbox saves changes first, also those that no command made.
func TestChangesFromOutsideAreSaved(t *testing.T) {
	t.Parallel()
	for name, save := range map[string]func(e *env){
		"checkpoint": func(e *env) { e.checkpoint(2) },
		"restore": func(e *env) {
			r, err := e.Restore(e.t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
			must(e.t, err)
			if r.Saved == nil || r.Saved.Gen != 2 {
				e.t.Errorf("saved = %+v, want generation 2", r.Saved)
			}
		},
		"suspend": func(e *env) {
			e.advance(31 * time.Minute)
			e.wantSuspended(e.sweep(), hakoniwa.ReasonIdle, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.create()
			e.run("echo one > file")
			e.checkpoint(1)
			e.writeFromOutside("file", "two\n")
			save(e)
			e.wantGens(2, 1)
			_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 2})
			must(t, err)
			e.wantOutput("cat file", "two\n")
		})
	}
}

// writeFromOutside changes the only sandbox without Exec.
func (e *env) writeFromOutside(name, content string) {
	e.t.Helper()
	refs, err := e.runtime.ListSandboxes(e.t.Context())
	must(e.t, err)
	if len(refs) != 1 {
		e.t.Fatalf("there are %d sandboxes", len(refs))
	}
	must(e.t, os.WriteFile(filepath.Join(e.runtime.Workspace(refs[0]), name), []byte(content), 0o600))
}
