package hakoniwa_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
)

// addSandbox puts a sandbox there behind the Manager's back.
func (e *env) addSandbox(namespace, id string, epoch int64) *hakoniwa.SandboxRef {
	e.t.Helper()
	ref, err := e.runtime.CreateSandbox(e.t.Context(), hakoniwa.SandboxSpec{
		Namespace:  namespace,
		SessionKey: hakoniwa.SessionKey(namespace, id),
		Epoch:      epoch,
		Token:      "unknown",
	})
	must(e.t, err)
	return ref
}

func (e *env) wantNames(want ...string) {
	e.t.Helper()
	refs, err := e.runtime.ListSandboxes(e.t.Context())
	must(e.t, err)
	got := make([]string, 0, len(refs))
	for _, ref := range refs {
		got = append(got, ref.Name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		e.t.Fatalf("sandboxes = %v, want %v", got, want)
	}
}

func (e *env) ensure(id string) {
	e.t.Helper()
	_, err := e.Ensure(e.t.Context(), ns, id, hakoniwa.EnsureRequest{})
	must(e.t, err)
}

func podName(id string, epoch int64) string {
	return hakoniwa.PodName(hakoniwa.SessionKey(ns, id), epoch)
}

func TestRebuildTakesOverOnlyActiveSandboxes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, name := range []string{id, "suspended", "lost"} {
		e.ensure(name)
	}
	e.run("echo unsaved > file")
	// The active epoch is neither the lowest nor the highest.
	_, err := e.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: hakoniwa.HeadGeneration, DiscardCurrent: true})
	must(t, err)
	e.run("echo kept > file")
	e.addSandbox(ns, id, 1)
	e.addSandbox(ns, id, 3)

	rec, err := e.states.LoadState(t.Context(), ns, "suspended")
	must(t, err)
	rec.Rev, rec.OpID, rec.Phase, rec.Clean = rec.Rev+1, "someone-else", hakoniwa.PhaseSuspended, new(true)
	must(t, e.states.AppendState(t.Context(), ns, "suspended", rec))
	lost := hakoniwa.SessionKey(ns, "lost")
	refs, err := e.runtime.ListSandboxes(t.Context())
	must(t, err)
	for _, ref := range refs {
		if ref.SessionKey == lost {
			must(t, e.runtime.DeleteSandbox(t.Context(), ref))
		}
	}
	e.addSandbox(ns, "no-record", 1)
	e.addSandbox("other", id, 2)
	e.addSandbox("Not valid", id, 2)

	e.restart()
	e.Sweep(t.Context())
	// What has no state record gets some time.
	held := make([]string, 0, 4)
	held = append(held, podName(id, 2), podName("no-record", 1))
	for _, namespace := range []string{"other", "Not valid"} {
		held = append(held, hakoniwa.PodName(hakoniwa.SessionKey(namespace, id), 2))
	}
	e.wantNames(held...)
	e.advance(9 * time.Minute)
	e.Sweep(t.Context())
	e.wantNames(held...)
	e.advance(time.Minute)
	e.Sweep(t.Context())
	e.wantNames(podName(id, 2))
	e.wantOutput("cat file", "kept\n")
	sessions, err := e.List(t.Context(), ns, hakoniwa.StateSuspended)
	must(t, err)
	if len(sessions) != 2 || sessions[0].ID != "lost" || sessions[0].Reason != hakoniwa.ReasonPodLost || *sessions[0].Clean ||
		sessions[1].ID != "suspended" || !*sessions[1].Clean {
		t.Errorf("suspended sessions = %+v", sessions)
	}
}

// Without the list of sessions every sandbox would look like an orphan.
func TestRebuildDeletesNothingBlindly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.restart()
	e.faults.fail(callListSessions, false)
	e.Sweep(t.Context())
	_, err := e.List(t.Context(), ns, "")
	wantErr(t, err, hakoniwa.ErrRebuilding)
	e.wantSandboxes(1)
	e.Sweep(t.Context())
	sessions, err := e.List(t.Context(), ns, hakoniwa.StateReady)
	must(t, err)
	if len(sessions) != 1 {
		t.Errorf("sessions = %+v", sessions)
	}
}

func TestRebuildFollowsRunningExec(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	release, _ := e.block()
	e.restart()
	e.Sweep(t.Context())
	s := e.get()
	if s.CurrentOp == nil || s.CurrentOp.Type != hakoniwa.OpExec {
		t.Fatalf("session = %+v, want it to be busy", s)
	}
	_, err := e.Exec(t.Context(), ns, id, shell("true"))
	wantErr(t, err, hakoniwa.ErrSessionBusy)
	release()
	same := shell("unused, as the ID decides")
	same.ExecID = "blocker"
	r, err := e.Exec(t.Context(), ns, id, same)
	must(t, err)
	if r.Status != hakoniwa.ExecCompleted || *r.ExitCode != 0 {
		t.Errorf("result = %+v", r)
	}
	e.wantOutput("echo free", "free\n")
}

// With the wrong state store, every sandbox looks like an orphan.
func TestManyOrphansAreNotDeleted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for i := range 3 {
		e.ensure(fmt.Sprint("known", i))
	}
	e.addSandbox(ns, "known0", 2) // not active, but not deleted either
	for i := range 5 {
		e.addSandbox(ns, fmt.Sprint("unknown", i), 1)
	}
	e.Sweep(t.Context())
	e.advance(10 * time.Minute)
	e.Sweep(t.Context())
	e.wantSandboxes(9)
	// Now they are not the majority any more.
	e.ensure("known3")
	e.ensure("known4")
	e.Sweep(t.Context())
	e.wantNames(podName("known0", 1), podName("known1", 1), podName("known2", 1), podName("known3", 1), podName("known4", 1))
}

func TestUnreachableSandboxIsLost(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.restart()
	e.SetTakeoverTimeout(0)
	e.faults.deaf.Store(true)
	e.wantSuspended(e.sweep(), hakoniwa.ReasonPodLost, false)
	e.wantSandboxes(0)
}

func TestTakeoverIsRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	e.run("echo kept > file")
	e.restart()
	e.faults.fail(callAgent, false)
	if s := e.sweep(); s.State != hakoniwa.StateReady || e.faults.pending() {
		t.Errorf("session = %+v, fault pending: %t", s, e.faults.pending())
	}
	e.wantOutput("cat file", "kept\n")
}

// An agent that refuses the token is there, so nothing is deleted.
func TestAgentRefusesToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.create()
	m, err := hakoniwa.New(hakoniwa.Config{
		States: e.states, Objects: e.store, Runtime: e.runtime,
		Secret: bytes.Repeat([]byte("x"), 32), Writer: "test",
	})
	must(t, err)
	e.Manager = m
	if s := e.sweep(); s.State != hakoniwa.StateReady {
		t.Errorf("session = %+v", s)
	}
	_, err = e.Exec(t.Context(), ns, id, shell("true"))
	wantErr(t, err, hakoniwa.ErrSandboxUnavailable)
	e.wantSandboxes(1)
}
