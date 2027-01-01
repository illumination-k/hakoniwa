package hakoniwa

import (
	"context"
	"fmt"
	"strconv"
)

// HeadGeneration stands for the current generation in RestoreRequest.
const HeadGeneration int64 = -1

// RestoreRequest says what to restore.
type RestoreRequest struct {
	// Gen is a generation, HeadGeneration, or 0 for the empty workspace.
	Gen int64
	// DiscardCurrent skips the checkpoint that normally saves the workspace
	// before it is replaced, and with it all changes since the last one.
	DiscardCurrent bool
}

// RestoreResult is the session after a restore.
type RestoreResult struct {
	Session *Session
	// Saved is the checkpoint of what was replaced. It is nil if there was no
	// sandbox or with DiscardCurrent.
	Saved *CheckpointResult
}

// Restore replaces the sandbox by a new one with the contents of a generation,
// which becomes the head. Newer generations are kept. It also resumes a
// suspended session, whatever that loses. If it fails before the switch, the
// session is as before.
func (m *Manager) Restore(ctx context.Context, namespace, id string, req RestoreRequest) (*RestoreResult, error) {
	if req.Gen < HeadGeneration {
		return nil, fmt.Errorf("%w: generation %d", ErrInvalidArgument, req.Gen)
	}
	s, err := m.acquire(namespace, id)
	if err != nil {
		return nil, err
	}
	defer m.release(s)
	if err = s.lock(ctx); err != nil {
		return nil, err
	}
	op, err := s.restore(ctx, req)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	saved, err := wait[*CheckpointResult](ctx, op)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		return nil, ErrNotFound // destroyed by another call meanwhile
	}
	return &RestoreResult{Session: s.describe(), Saved: saved}, nil
}

// restore starts the operation or returns the one in progress that restores
// the same generation. It requires s.mu.
func (s *session) restore(ctx context.Context, req RestoreRequest) (*operation, error) {
	target := strconv.FormatInt(req.Gen, 10)
	if s.op != nil && s.op.typ == OpRestore && s.op.target == target {
		return s.op, nil
	}
	if err := s.idle(); err != nil {
		return nil, err
	}
	if err := s.exists(); err != nil {
		return nil, err
	}
	gen := req.Gen
	if gen == HeadGeneration {
		gen = s.head()
	}
	if gen != 0 && s.manifest(gen) == nil {
		return nil, fmt.Errorf("%w: %d", ErrGenerationNotFound, gen)
	}
	save := s.sandbox != nil && !req.DiscardCurrent
	limits := s.m.config.Limits
	timeout := limits.CheckpointTimeout + limits.StartTimeout + limits.RestoreTimeout
	return s.start(ctx, OpRestore, target, timeout, func(ctx context.Context, opID string) (any, error) {
		var saved *CheckpointResult
		if save {
			var err error
			if saved, err = s.checkpoint(ctx, opID, KindPreRestore, nil, gen); err != nil {
				return nil, fmt.Errorf("save the workspace before restoring: %w", err)
			}
		}
		return saved, s.provision(ctx, opID, gen, func(*SessionRecord) {})
	}), nil
}
