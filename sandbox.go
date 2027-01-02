package hakoniwa

import (
	"context"
	"errors"
	"fmt"
)

// sandboxes returns all sandboxes of this session, whatever their epoch.
func (s *session) sandboxes(ctx context.Context) ([]*SandboxRef, error) {
	all, err := s.m.config.Runtime.ListSandboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("hakoniwa: list sandboxes: %w", err)
	}
	var own []*SandboxRef
	for _, ref := range all {
		if ref.SessionKey == s.key {
			own = append(own, ref)
		}
	}
	return own, nil
}

// reap deletes the sandboxes of this session except the active one. Going by
// the list also finds those whose creation seemed to fail. The caller must be
// the current operation and no write may be pending, as that could be the one
// that makes another sandbox active.
func (s *session) reap(ctx context.Context) error {
	if err := s.m.fenced(); err != nil {
		return err // they may belong to the other writer
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	sandboxes, err := s.sandboxes(ctx)
	if err != nil {
		return err
	}
	active := s.snapshot().sandbox
	var errs []error
	for _, ref := range sandboxes {
		if active != nil && ref.Epoch == active.Epoch {
			continue
		}
		if err := s.m.config.Runtime.DeleteSandbox(ctx, ref); err != nil {
			errs = append(errs, fmt.Errorf("hakoniwa: delete sandbox %s: %w", ref.Name, err))
		}
	}
	return errors.Join(errs...)
}
