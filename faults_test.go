package hakoniwa_test

import (
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
)

// TestRetryAfterFault breaks every step of every operation once, before its
// effect and after it, and then repeats the operation, with the same Manager
// and with a new one. The result must be that of an undisturbed run.
func TestRetryAfterFault(t *testing.T) {
	t.Parallel()
	operations := []struct {
		name  string
		calls []string
		setup func(e *env)
		run   func(e *env) error
		check func(e *env)
	}{
		{
			name:  "create",
			calls: []string{callW1, callCreate, callW2},
			setup: func(*env) {},
			run: func(e *env) error {
				_, err := e.Ensure(e.t.Context(), ns, id, hakoniwa.EnsureRequest{})
				return err
			},
			check: func(e *env) {
				e.wantOutput("ls", "")
				e.wantSandboxes(1)
			},
		},
		{
			name:  "resume",
			calls: []string{callW1, callCreate, callPresignGet, callW2},
			setup: func(e *env) {
				e.create()
				e.run("echo one > file")
				e.checkpoint(1)
				e.suspend(true)
			},
			run: func(e *env) error {
				_, err := e.Ensure(e.t.Context(), ns, id, hakoniwa.EnsureRequest{})
				return err
			},
			check: func(e *env) {
				e.wantOutput("cat file", "one\n")
				e.wantGens(1)
			},
		},
		{
			name:  "checkpoint",
			calls: []string{callPresignPut, callHead, callCommit},
			setup: func(e *env) {
				e.create()
				e.run("echo one > file")
			},
			run: func(e *env) error {
				r, err := e.Checkpoint(e.t.Context(), ns, id, hakoniwa.CheckpointRequest{})
				if err == nil && r.Gen != 1 {
					return fmt.Errorf("generation = %d, want 1", r.Gen)
				}
				return err
			},
			check: func(e *env) {
				e.wantGens(1)
				e.run("echo two > file")
				e.checkpoint(2)
			},
		},
		{
			name:  "restore",
			calls: []string{callPresignPut, callHead, callCommit, callW1, callCreate, callPresignGet, callW2},
			setup: func(e *env) {
				e.create()
				e.run("echo one > file")
				e.checkpoint(1)
				e.run("echo two > file")
				e.checkpoint(2)
				e.run("echo unsaved > file")
			},
			run: func(e *env) error {
				_, err := e.Restore(e.t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1})
				return err
			},
			check: func(e *env) {
				e.wantOutput("cat file", "one\n")
				e.wantGens(3, 2, 1)
				e.wantSandboxes(1)
				if got := e.get().HeadGen; got != 1 {
					e.t.Errorf("head = %d, want 1", got)
				}
			},
		},
		{
			name:  "destroy",
			calls: []string{callEnd, callDelete},
			setup: func(e *env) { e.create() },
			run:   func(e *env) error { return e.Destroy(e.t.Context(), ns, id, time.Hour) },
			check: func(e *env) {
				e.wantSandboxes(0)
				if got := e.get().State; got != hakoniwa.StateDestroyed {
					e.t.Errorf("state = %s", got)
				}
			},
		},
		{
			name:  "purge",
			calls: []string{callEnd, callDelete, callDeleteChunk, callDeleteSession},
			setup: func(e *env) {
				e.create()
				e.run("echo one > file")
				e.checkpoint(1)
			},
			run: func(e *env) error {
				err := e.Destroy(e.t.Context(), ns, id, 0)
				if errors.Is(err, hakoniwa.ErrNotFound) {
					return nil // an earlier attempt did it all
				}
				return err
			},
			check: func(e *env) {
				e.wantSandboxes(0)
				if n := e.objects(""); n != 0 {
					e.t.Errorf("%d objects are left", n)
				}
			},
		},
	}
	for _, op := range operations {
		for _, call := range op.calls {
			for _, lost := range []bool{false, true} {
				for _, restart := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/lost=%t/restart=%t", op.name, call, lost, restart), func(t *testing.T) {
						t.Parallel()
						e := newEnv(t)
						op.setup(e)
						e.faults.fail(call, lost)
						wantErr(t, op.run(e), errInjected)
						if restart {
							e.restart()
						}
						must(t, op.run(e))
						op.check(e)
						if e.faults.pending() {
							t.Error("the fault was not hit")
						}
					})
				}
			}
		}
	}
}

// Until the switch a failed restore must not be noticeable.
func TestFailedRestoreKeepsSandbox(t *testing.T) {
	t.Parallel()
	for _, call := range []string{callCreate, callPresignGet} {
		e := newEnv(t)
		e.create()
		e.run("echo one > file")
		e.checkpoint(1)
		e.run("echo unsaved > file")
		e.faults.fail(call, true)
		_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1, DiscardCurrent: true})
		wantErr(t, err, errInjected)
		e.wantSandboxes(1)
		e.wantOutput("cat file", "unsaved\n")
		e.checkpoint(2)
	}
}

// Whatever comes after a switch of unknown outcome, it must use the sandbox
// that is active according to the store.
func TestUnknownSwitchIsSettledFirst(t *testing.T) {
	t.Parallel()
	for _, lost := range []bool{false, true} {
		e := newEnv(t)
		e.create()
		e.run("echo one > file")
		e.checkpoint(1)
		e.run("echo unsaved > file")
		e.faults.fail(callW2, lost)
		_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 1, DiscardCurrent: true})
		wantErr(t, err, errInjected)
		e.wantOutput("cat file", "one\n")
		rec, err := e.states.LoadState(t.Context(), ns, id)
		must(t, err)
		if rec.EpochActive != 2 {
			t.Errorf("active epoch = %d, want 2", rec.EpochActive)
		}
	}
}

func TestLeftoverSandboxIsDeletedLater(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.faults.fail(callDelete, false)
	restore := hakoniwa.RestoreRequest{Gen: 0}
	_, err := e.Restore(t.Context(), ns, id, restore)
	must(t, err)
	e.wantSandboxes(2)
	_, err = e.Restore(t.Context(), ns, id, restore)
	must(t, err)
	e.wantSandboxes(1)
}

// wantFenced checks that the Manager does nothing any more.
func (e *env) wantFenced() {
	e.t.Helper()
	ctx := e.t.Context()
	_, ensureErr := e.Ensure(ctx, ns, "other", hakoniwa.EnsureRequest{})
	_, getErr := e.Get(ctx, ns, id)
	_, listErr := e.List(ctx, ns, "")
	_, execErr := e.Exec(ctx, ns, id, shell("true"))
	_, getExecErr := e.GetExec(ctx, ns, id, "e1")
	_, cancelExecErr := e.CancelExec(ctx, ns, id, "e1")
	_, checkpointErr := e.Checkpoint(ctx, ns, id, hakoniwa.CheckpointRequest{})
	_, gensErr := e.ListGenerations(ctx, ns, id)
	_, restoreErr := e.Restore(ctx, ns, id, hakoniwa.RestoreRequest{})
	for name, err := range map[string]error{
		"Ensure":          ensureErr,
		"Get":             getErr,
		"List":            listErr,
		"Exec":            execErr,
		"GetExec":         getExecErr,
		"CancelExec":      cancelExecErr,
		"Checkpoint":      checkpointErr,
		"ListGenerations": gensErr,
		"Restore":         restoreErr,
		"Destroy":         e.Destroy(ctx, ns, id, 0),
		"Run":             e.Run(ctx),
	} {
		if !errors.Is(err, hakoniwa.ErrFenced) {
			e.t.Errorf("%s: error = %v, want ErrFenced", name, err)
		}
	}
}

func TestFencedByStateRecord(t *testing.T) {
	t.Parallel()
	for _, call := range []string{callW1, callW2} {
		t.Run(call, func(t *testing.T) {
			e := newEnv(t)
			e.create()
			e.faults.hook(call, func() { e.record(func(rec *hakoniwa.SessionRecord) { rec.EpochIssued++ }) })
			_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: 0})
			wantErr(t, err, hakoniwa.ErrFenced)
			e.wantFenced()
			// Any sandbox may be in use by the other writer now.
			if call == callW2 {
				e.wantSandboxes(2)
			} else {
				e.wantSandboxes(1)
			}
		})
	}
}

func TestFencedByManifest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	_, err := e.Ensure(t.Context(), ns, "busy", hakoniwa.EnsureRequest{})
	must(t, err)
	busy := make(chan error, 1)
	go func() {
		_, execErr := e.Exec(t.Context(), ns, "busy", shell("sleep 2"))
		busy <- execErr
	}()
	e.waitFor("the other session", func() bool {
		s, getErr := e.Get(t.Context(), ns, "busy")
		return getErr == nil && s.CurrentOp != nil
	})
	e.run("echo one > file")
	must(t, e.states.CommitGeneration(t.Context(), ns, id, foreignManifest(id)))
	_, err = e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
	wantErr(t, err, hakoniwa.ErrFenced)
	wantErr(t, <-busy, hakoniwa.ErrFenced)
	e.wantFenced()
	if m, err := e.states.ListGenerations(t.Context(), ns, id); err != nil || m[0].OpID != foreignOpID {
		t.Errorf("the other writer's generation was touched: %v, %v", m, err)
	}
}

// Not finding out who wrote a document is not the same as somebody else having
// written it.
func TestUnreadableConflictDoesNotFence(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	e.faults.fail(callCommit, true)
	_, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{})
	wantErr(t, err, errInjected)
	// The repetition meets the manifest of the first attempt.
	e.faults.fail(callGet, false)
	_, err = e.Get(t.Context(), ns, id)
	wantErr(t, err, errInjected)
	if errors.Is(err, hakoniwa.ErrFenced) || errors.Is(err, hakoniwa.ErrConflict) {
		t.Fatalf("error = %v, want neither ErrFenced nor ErrConflict", err)
	}
	if got := e.get().HeadGen; got != 1 {
		t.Errorf("head = %d, want 1", got)
	}
	e.run("echo two > file")
	e.checkpoint(2)
}

// A manifest that no store accepts must not become a pending write, which would
// block the session for good.
func TestLyingAgentDoesNotBlockSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo one > file")
	for pattern, say := range map[string]string{
		`"file_count":[0-9]+`: `"file_count":-1`,
		`"keep":0`:            `"keep":1`,
		`"keep":0,`:           `"keep":-1,`,
		`"chunks":\[.*?\]`:    `"chunks":[]`,
		`"bytes":[0-9]+`:      `"bytes":0`,
	} {
		e.faults.lie.Store(&lie{regexp.MustCompile(pattern), say})
		if _, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{}); err == nil {
			t.Fatalf("%s: the checkpoint succeeded", say)
		}
		if got := e.chunks(); got != 0 {
			t.Errorf("%s: %d chunks were uploaded", say, got)
		}
	}
	e.faults.lie.Store(nil)
	e.checkpoint(1)
}

// What is stored is checked before it becomes part of a generation.
func TestWrongUploadIsNotCommitted(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		unverified bool // by the storage
		stored     func(chunk []byte) []byte
	}{
		"incomplete": {true, func(chunk []byte) []byte { return chunk[1:] }},
		"different":  {false, func(chunk []byte) []byte { return make([]byte, len(chunk)) }},
	} {
		e := newEnv(t)
		e.store.AcceptAnyUpload = tt.unverified
		e.runtime.ChunkBytes = 100
		e.create()
		e.run("echo one > file")
		e.faults.hook(callHead, func() {
			objects, err := e.store.List(t.Context(), hakoniwa.SessionPrefix(ns, id)+"gens/")
			must(t, err)
			if len(objects) < 2 {
				t.Fatalf("there are %d chunks, too few for this test", len(objects))
			}
			last := objects[len(objects)-1].Key
			content, err := e.store.Get(t.Context(), last)
			must(t, errors.Join(err, e.store.Delete(t.Context(), last), e.store.Create(t.Context(), last, tt.stored(content))))
			e.faults.hook(callHead, func() {})
		})
		if r, err := e.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{}); err == nil {
			t.Errorf("%s: checkpoint = %+v", name, r)
		}
		e.wantGens()
		e.checkpoint(1)
	}
}

func TestStop(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	if e.Ready() {
		t.Error("ready before the sandboxes are known")
	}
	e.Sweep(t.Context())
	if !e.Ready() {
		t.Error("not ready after the rebuild")
	}
	_, wait := e.block()
	e.Stop()
	wantErr(t, wait(), hakoniwa.ErrFenced)
	e.wantFenced()
	if e.Ready() {
		t.Error("ready after Stop")
	}
	e.wantSandboxes(1) // for the next Manager
}
