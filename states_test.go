package hakoniwa_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
)

// suspend leaves the session suspended, as reclaiming an idle one will do.
func (e *env) suspend(clean bool) {
	e.t.Helper()
	e.record(func(rec *hakoniwa.SessionRecord) {
		rec.Phase, rec.Reason, rec.Clean = hakoniwa.PhaseSuspended, "idle", &clean
	})
	e.restart()
}

// TestStateTable covers every cell of the table in docs/DESIGN-v2-full.md
// §4.1.
func TestStateTable(t *testing.T) {
	t.Parallel()
	// ready has generation 1 with "one" and unsaved changes.
	ready := func(e *env) {
		e.create()
		e.run("echo one > file")
		e.checkpoint(1)
		e.run("echo unsaved > file")
	}
	noop := func() {}

	states := []struct {
		name  string
		state hakoniwa.State // empty if unknown
		// setup returns what lets a blocked operation go on.
		setup func(e *env) (release func())

		ensure     error
		outcome    hakoniwa.EnsureOutcome
		exec       error
		checkpoint error
		restore    error
	}{
		{
			name:       "unknown",
			setup:      func(*env) func() { return noop },
			outcome:    hakoniwa.OutcomeCreated,
			exec:       hakoniwa.ErrNotFound,
			checkpoint: hakoniwa.ErrNotFound,
			restore:    hakoniwa.ErrNotFound,
		},
		{
			name:  "provisioning",
			state: hakoniwa.StateProvisioning,
			setup: func(e *env) func() {
				block := make(chan struct{})
				e.faults.hook(callCreate, func() { <-block })
				done := make(chan error, 1)
				go func() {
					_, err := e.Ensure(e.t.Context(), ns, id, hakoniwa.EnsureRequest{})
					done <- err
				}()
				e.waitOperation(hakoniwa.OpEnsure)
				return func() {
					close(block)
					if err := <-done; err != nil {
						e.t.Error(err)
					}
				}
			},
			outcome:    hakoniwa.OutcomeCreated, // joined
			exec:       hakoniwa.ErrSessionBusy,
			checkpoint: hakoniwa.ErrSessionBusy,
			restore:    hakoniwa.ErrSessionBusy,
		},
		{
			name:    "ready",
			state:   hakoniwa.StateReady,
			setup:   func(e *env) func() { ready(e); return noop },
			outcome: hakoniwa.OutcomeUnchanged,
		},
		{
			name:  "ready and busy",
			state: hakoniwa.StateReady,
			setup: func(e *env) func() {
				ready(e)
				release, _ := e.block()
				return release
			},
			outcome:    hakoniwa.OutcomeUnchanged,
			exec:       hakoniwa.ErrSessionBusy,
			checkpoint: hakoniwa.ErrSessionBusy,
			restore:    hakoniwa.ErrSessionBusy,
		},
		{
			name:       "suspended, clean",
			state:      hakoniwa.StateSuspended,
			setup:      func(e *env) func() { ready(e); e.suspend(true); return noop },
			outcome:    hakoniwa.OutcomeResumed,
			exec:       hakoniwa.ErrSessionSuspended,
			checkpoint: hakoniwa.ErrSessionSuspended,
		},
		{
			name:       "suspended, not clean",
			state:      hakoniwa.StateSuspended,
			setup:      func(e *env) func() { ready(e); e.suspend(false); return noop },
			ensure:     hakoniwa.ErrRollbackRequired,
			exec:       hakoniwa.ErrSessionSuspended,
			checkpoint: hakoniwa.ErrSessionSuspended,
		},
		{
			name:  "destroyed",
			state: hakoniwa.StateDestroyed,
			setup: func(e *env) func() {
				ready(e)
				must(e.t, e.Destroy(e.t.Context(), ns, id, hakoniwa.MaxRetention))
				return noop
			},
			ensure:     hakoniwa.ErrSessionDestroyed,
			exec:       hakoniwa.ErrSessionDestroyed,
			checkpoint: hakoniwa.ErrSessionDestroyed,
			restore:    hakoniwa.ErrSessionDestroyed,
		},
		{
			name:  "purging",
			state: hakoniwa.StatePurging,
			setup: func(e *env) func() {
				ready(e)
				e.record(func(rec *hakoniwa.SessionRecord) { rec.Phase = hakoniwa.PhasePurging })
				e.restart()
				return noop
			},
			ensure:     hakoniwa.ErrSessionPurging,
			exec:       hakoniwa.ErrSessionPurging,
			checkpoint: hakoniwa.ErrSessionPurging,
			restore:    hakoniwa.ErrSessionPurging,
		},
	}
	for _, st := range states {
		cell := func(operation string, want error, run func(t *testing.T, e *env, release func()) error) {
			t.Run(st.name+"/"+operation, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				release := st.setup(e)
				if st.state != "" {
					if got := e.get().State; got != st.state {
						t.Fatalf("state = %s, want %s", got, st.state)
					}
				}
				err := run(t, e, release)
				if !errors.Is(err, want) || want == nil && err != nil {
					t.Fatalf("error = %v, want %v", err, want)
				}
				if suspended, ok := errors.AsType[*hakoniwa.SuspendedError](err); ok != (st.state == hakoniwa.StateSuspended && err != nil) ||
					ok && (suspended.Reason != "idle" || suspended.HeadGen != 1 || suspended.HeadCreatedAt == nil) {
					t.Errorf("details = %+v", suspended)
				}
			})
		}
		cell("ensure", st.ensure, func(t *testing.T, e *env, release func()) error {
			if st.state == hakoniwa.StateProvisioning {
				// Joining means waiting, so this call must already be there.
				released := make(chan struct{})
				time.AfterFunc(50*time.Millisecond, func() { release(); close(released) })
				defer func() { <-released }()
			} else {
				defer release() // ready sessions must not wait
			}
			r, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{})
			if err == nil && r.Outcome != st.outcome {
				t.Errorf("outcome = %s, want %s", r.Outcome, st.outcome)
			}
			if err == nil && r.Outcome == hakoniwa.OutcomeResumed {
				e.wantOutput("cat file", "one\n")
				e.wantSandboxes(1)
			}
			return err
		})
		cell("exec", st.exec, func(t *testing.T, e *env, release func()) error {
			defer release()
			_, err := e.Exec(t.Context(), ns, id, shell("true"))
			return err
		})
		cell("checkpoint", st.checkpoint, func(t *testing.T, e *env, release func()) error {
			defer release()
			_, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
			return err
		})
		cell("restore", st.restore, func(t *testing.T, e *env, release func()) error {
			defer release()
			_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
			if err == nil {
				e.wantOutput("cat file", "one\n")
			}
			return err
		})
	}
}

func TestLostSandboxNeedsRestore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	refs, err := e.runtime.ListSandboxes(t.Context())
	must(t, err)
	must(t, e.runtime.DeleteSandbox(t.Context(), refs[0]))
	e.restart()
	if s := e.get(); s.State != hakoniwa.StateSuspended || s.Reason != hakoniwa.ReasonPodLost || *s.Clean {
		t.Errorf("session = %+v", s)
	}
	_, err = e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{})
	wantErr(t, err, hakoniwa.ErrRollbackRequired)
	_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: hakoniwa.HeadGeneration})
	must(t, err)
	e.wantOutput("cat file", "one\n")
}

// stoppedRuntime reports all sandboxes as stopped, as after an eviction.
type stoppedRuntime struct{ hakoniwa.Runtime }

func (r stoppedRuntime) ListSandboxes(ctx context.Context) ([]*hakoniwa.SandboxRef, error) {
	refs, err := r.Runtime.ListSandboxes(ctx)
	for _, ref := range refs {
		ref.Stopped = true
	}
	return refs, err
}

func TestStoppedSandboxIsLostAndReaped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	m, err := hakoniwa.New(hakoniwa.Config{
		States:  e.states,
		Objects: e.store,
		Runtime: stoppedRuntime{e.runtime},
		Secret:  bytes.Repeat([]byte("s"), 32),
		Writer:  "test",
	})
	must(t, err)
	e.Manager = m
	if s := e.get(); s.State != hakoniwa.StateSuspended || s.Reason != hakoniwa.ReasonPodLost {
		t.Errorf("session = %+v", s)
	}
	_, err = e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: hakoniwa.HeadGeneration})
	must(t, err)
	e.wantSandboxes(1)
}

func TestEnsureRefusesWhatCannotStart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, spec := range []hakoniwa.SessionSpec{
		{Template: "large"},
		{Env: map[string]string{"": "x"}},
		{Env: map[string]string{"A=B": "x"}},
		{Env: map[string]string{"HK_POD_TOKEN": "x"}},
		{Env: map[string]string{"A": "x\x00"}},
	} {
		_, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{Spec: spec})
		wantErr(t, err, hakoniwa.ErrInvalidArgument)
	}
	_, err := e.Get(t.Context(), ns, id)
	wantErr(t, err, hakoniwa.ErrNotFound)
}

func TestRestoreJoins(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.checkpoint(1)
	e.suspend(false)
	block := make(chan struct{})
	e.faults.hook(callCreate, func() { <-block })
	errs := make(chan error)
	restore := func() {
		_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
		errs <- err
	}
	go restore()
	e.waitOperation(hakoniwa.OpRestore)
	go restore()
	// Ensure would have been refused, but somebody else accepted the loss.
	go func() {
		_, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{})
		errs <- err
	}()
	_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 0})
	wantErr(t, err, hakoniwa.ErrSessionBusy)
	wantErr(t, e.Destroy(t.Context(), ns, id, 0), hakoniwa.ErrSessionBusy)
	close(block)
	for range 3 {
		must(t, <-errs)
	}
	e.wantSandboxes(1)
}
