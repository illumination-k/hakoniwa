package hakoniwa

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Reasons for a session to be suspended.
const (
	// ReasonStartFailed means that the first sandbox never started.
	ReasonStartFailed = "start_failed"
	// ReasonPodLost means that the sandbox disappeared, and with it any changes
	// since the last checkpoint.
	ReasonPodLost = "pod_lost"
	// ReasonIdle means that nobody used the session for its idle timeout.
	ReasonIdle = "idle"
	// ReasonExpired means that the sandbox reached Limits.SandboxLifetime.
	ReasonExpired = "expired"
)

// session is the working copy of a session.
type session struct {
	m    *Manager
	name sessionName
	key  string
	refs atomic.Int64

	// writing serializes access to the StateStore. It is taken before mu.
	writing sync.Mutex
	loaded  bool // guarded by writing

	mu sync.Mutex
	op *operation
	// pending is a durable write whose outcome is not known yet.
	pending *write
	contents
	lastActive time.Time
	// suspendRetry is when to try again after a failure to suspend.
	suspendRetry      time.Time
	lastOp            *Operation
	lastCheckpointErr error
}

// lock locks s.mu once the session is loaded and up to date. This is how every
// call begins.
func (s *session) lock(ctx context.Context) error {
	for {
		if err := s.sync(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		if s.pending == nil {
			return nil
		}
		s.mu.Unlock() // another operation came and failed in between
	}
}

// lockAfter is lock, but first waits for the end of operations that await
// selects. await is called with s.mu locked and may cancel the operation.
func (s *session) lockAfter(ctx context.Context, await func(*operation) bool) error {
	for {
		if err := s.lock(ctx); err != nil {
			return err
		}
		op := s.op
		if op == nil || !await(op) {
			return nil
		}
		s.mu.Unlock()
		select {
		case <-op.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// state requires s.mu and that the session exists.
func (s *session) state() State {
	if s.provisioning() {
		return StateProvisioning
	}
	switch s.rec.Phase {
	case PhaseActive:
		return StateReady
	case PhaseSuspended:
		return StateSuspended
	case PhaseDestroyed:
		return StateDestroyed
	default:
		return StatePurging
	}
}

// provisioning tells whether a sandbox is being started while there is none.
// It requires s.mu.
func (s *session) provisioning() bool {
	return s.op != nil && (s.op.typ == OpEnsure || s.op.typ == OpRestore) && s.sandbox == nil
}

// exists returns nil for sessions whose data can be used. It requires s.mu.
func (s *session) exists() error {
	switch {
	case s.rec == nil:
		return ErrNotFound
	case s.rec.Phase == PhaseDestroyed:
		return ErrSessionDestroyed
	case s.rec.Phase == PhasePurging:
		return ErrSessionPurging
	}
	return nil
}

// idle returns nil if no operation is in progress. It requires s.mu.
func (s *session) idle() error {
	if s.op != nil {
		return fmt.Errorf("%w: %s is in progress", ErrSessionBusy, s.op.typ)
	}
	return nil
}

// ready returns nil if the session has a sandbox. It requires s.mu.
func (s *session) ready() error {
	if s.provisioning() {
		return s.idle()
	}
	if err := s.exists(); err != nil {
		return err
	}
	if s.rec.Phase == PhaseSuspended {
		return s.suspended(ErrSessionSuspended)
	}
	return nil
}

// suspended requires s.mu.
func (s *session) suspended(err error) error {
	e := &SuspendedError{Err: err, Reason: s.rec.Reason, Clean: s.clean(), HeadGen: s.head()}
	if m := s.manifest(e.HeadGen); m != nil {
		e.HeadCreatedAt = new(m.CreatedAt)
	}
	return e
}

// clean requires s.mu. Not knowing counts as not clean.
func (s *session) clean() bool { return s.rec.Clean != nil && *s.rec.Clean }
