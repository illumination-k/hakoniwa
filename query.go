package hakoniwa

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"
)

// State is what a session looks like from outside. It is the durable Phase,
// except while a sandbox is being started.
type State string

// Session states.
const (
	StateProvisioning State = "PROVISIONING"
	StateReady        State = "READY"
	StateSuspended    State = "SUSPENDED"
	StateDestroyed    State = "DESTROYED"
	StatePurging      State = "PURGING"
)

// Session describes a session at one moment.
type Session struct {
	Namespace string
	ID        string
	// Incarnation changes when a session is recreated after its data was
	// deleted.
	Incarnation string
	// SharedSubPath is where the shared volume has the /shared/session of this
	// incarnation. It is empty without Config.Shared.
	SharedSubPath string
	State         State
	// Reason and Clean describe a suspended session; see SuspendedError.
	Reason string
	Clean  *bool
	// HeadGen is the current generation; 0 is the empty workspace.
	HeadGen            int64
	Spec               SessionSpec
	Labels             map[string]string
	IdleTimeoutSeconds int64
	CreatedAt          time.Time
	// IdleDeadline is set for ready sessions without an operation.
	IdleDeadline *time.Time
	// SandboxDeadline is when the sandbox, if there is one, reaches
	// Limits.SandboxLifetime.
	SandboxDeadline *time.Time
	// RetainUntil is when the data of a destroyed session expires.
	RetainUntil *time.Time

	// CurrentOp is the operation in progress, LastOp the one before. LastOp
	// and LastCheckpointErr do not survive a restart.
	CurrentOp         *Operation
	LastOp            *Operation
	LastCheckpointErr error
}

// describe requires s.mu and that the session exists.
func (s *session) describe() *Session {
	rec := s.rec
	d := &Session{
		Namespace:          rec.Namespace,
		ID:                 rec.SessionID,
		Incarnation:        rec.Incarnation,
		State:              s.state(),
		HeadGen:            s.head(),
		Spec:               SessionSpec{Template: rec.Spec.Template, Env: maps.Clone(rec.Spec.Env)},
		Labels:             maps.Clone(rec.Labels),
		IdleTimeoutSeconds: rec.IdleTimeoutSeconds,
		CreatedAt:          rec.CreatedAt,
		LastCheckpointErr:  s.lastCheckpointErr,
	}
	if s.m.config.Shared != nil {
		d.SharedSubPath = SharedSubPath(s.key, rec.Incarnation)
	}
	if d.State == StateSuspended {
		d.Reason = rec.Reason
		d.Clean = new(s.clean())
	}
	if d.State == StateReady && s.op == nil {
		d.IdleDeadline = new(s.lastActive.Add(time.Duration(rec.IdleTimeoutSeconds) * time.Second))
	}
	if s.sandbox != nil {
		d.SandboxDeadline = new(s.sandbox.CreatedAt.Add(s.m.config.Limits.SandboxLifetime))
	}
	if rec.RetainUntil != nil {
		d.RetainUntil = new(*rec.RetainUntil)
	}
	if s.op != nil {
		d.CurrentOp = &Operation{ID: s.op.id, Type: s.op.typ, Status: OpRunning}
	}
	if s.lastOp != nil {
		d.LastOp = new(*s.lastOp)
	}
	return d
}

// Get describes a session. It changes nothing.
func (m *Manager) Get(ctx context.Context, namespace, id string) (*Session, error) {
	s, err := m.acquire(namespace, id)
	if err != nil {
		return nil, err
	}
	defer m.release(s)
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	if s.rec == nil {
		return nil, ErrNotFound
	}
	return s.describe(), nil
}

// List describes the sessions of a namespace, ordered by ID. An empty state
// selects all. It fails with ErrRebuilding until Run has found out which
// sandboxes exist.
func (m *Manager) List(ctx context.Context, namespace string, state State) ([]*Session, error) {
	if err := errors.Join(ValidateNamespace(namespace), m.fenced()); err != nil {
		return nil, err
	}
	if !m.rebuilt.Load() {
		return nil, ErrRebuilding
	}
	ids, err := m.config.States.ListSessions(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("hakoniwa: list sessions: %w", err)
	}
	sessions := make([]*Session, 0, len(ids))
	for _, id := range ids {
		d, err := m.Get(ctx, namespace, id)
		if errors.Is(err, ErrNotFound) {
			continue // deleted meanwhile, or leftovers without a state
		}
		if err != nil {
			return nil, err
		}
		if state == "" || d.State == state {
			sessions = append(sessions, d)
		}
	}
	return sessions, nil
}
