package hakoniwa

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Destroy stops the sandbox, including a running exec, without saving it. The
// generations are kept for the given time, at most MaxRetention, and deleted
// at once if it is 0. With Config.Shared, what is on the shared volume is deleted
// some time after them. Repeating it is safe; an ErrNotFound then means that
// everything is gone. An existing retention time is only changed by 0.
func (m *Manager) Destroy(ctx context.Context, namespace, id string, retain time.Duration) error {
	if retain < 0 || retain > MaxRetention {
		return fmt.Errorf("%w: retention of %s", ErrInvalidArgument, retain)
	}
	s, err := m.acquire(namespace, id)
	if err != nil {
		return err
	}
	defer m.release(s)
	err = s.lockAfter(ctx, func(op *operation) bool {
		if op.typ != OpExec {
			return false
		}
		op.cancel(ErrSessionDestroyed)
		return true
	})
	if err != nil {
		return err
	}
	op, err := s.destroy(ctx, retain)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	_, err = wait[struct{}](ctx, op)
	return err
}

// destroy requires s.mu.
func (s *session) destroy(ctx context.Context, retain time.Duration) (*operation, error) {
	if err := s.idle(); err != nil {
		return nil, err
	}
	if s.rec == nil {
		return nil, ErrNotFound
	}
	phase := PhaseDestroyed
	if retain == 0 || s.rec.Phase == PhasePurging {
		phase = PhasePurging
	}
	return s.start(ctx, OpDestroy, "", destroyTimeout, func(ctx context.Context, opID string) (any, error) {
		// Before the end is recorded, so that a crash right after that does not
		// leave files that nobody knows of.
		if err := s.recordPendingSweep(ctx); err != nil {
			return nil, err
		}
		// Recorded first: a sandbox that remains after that is known to be
		// garbage, while an active session without one counts as an accident.
		if err := s.recordEnd(ctx, opID, phase, retain); err != nil {
			return nil, err
		}
		if err := s.reap(ctx); err != nil {
			return nil, err
		}
		if phase == PhasePurging {
			return struct{}{}, s.purge(ctx)
		}
		return struct{}{}, nil
	}), nil
}

// recordEnd does nothing when Destroy is repeated.
func (s *session) recordEnd(ctx context.Context, opID string, phase Phase, retain time.Duration) error {
	if s.snapshot().rec.Phase == phase {
		return nil
	}
	return s.appendState(ctx, opID, func(rec *SessionRecord) error {
		now := s.m.config.Now().UTC()
		rec.Phase, rec.Reason, rec.Clean = phase, "", nil
		rec.SuspendedAt = nil
		if rec.DestroyedAt == nil {
			rec.DestroyedAt = &now
		}
		rec.RetainUntil = new(now.Add(retain))
		return nil
	}, func() {
		s.sandbox = nil
		s.dirty, s.baseCorrupt = false, false
	})
}

// purge deletes all data of a session in phase PURGING. The latest state
// record goes last, so an interrupted purge can be repeated.
func (s *session) purge(ctx context.Context) error {
	config := &s.m.config
	objects, err := config.Objects.List(ctx, SessionPrefix(s.name.namespace, s.name.id))
	if err != nil {
		return fmt.Errorf("hakoniwa: list chunks: %w", err)
	}
	for _, object := range objects {
		// Manifests and state records may be in the same bucket, but they are
		// the business of the StateStore. The rest are chunks, including
		// those that never became a generation.
		if strings.HasSuffix(object.Key, ".json") {
			continue
		}
		if err := config.Objects.Delete(ctx, object.Key); err != nil {
			return fmt.Errorf("hakoniwa: delete chunk: %w", err)
		}
	}
	if err := s.m.fenced(); err != nil {
		return err
	}
	if err := config.States.DeleteSession(ctx, s.name.namespace, s.name.id); err != nil {
		return fmt.Errorf("hakoniwa: delete session: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.contents = contents{}
	return nil
}
