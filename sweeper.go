package hakoniwa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// Run does the background work until ctx is canceled, and then returns nil, or
// until the Manager has to stop, and then returns an ErrFenced. It starts by
// taking over the sandboxes that exist. Operations other than List do not
// depend on it.
func (m *Manager) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(m.running, cancel)()
	var wg sync.WaitGroup
	wg.Go(func() { repeat(ctx, m.config.SweepInterval, m.sweep) })
	// Separate, as going through the storage may take long.
	wg.Go(func() { repeat(ctx, m.config.CollectInterval, m.collect) })
	if shared := m.config.Shared; shared != nil && shared.SweepInterval > 0 {
		wg.Go(func() { repeat(ctx, shared.SweepInterval, m.sweepShared) })
	}
	wg.Wait()
	return m.fenced()
}

// repeat calls f at once and then at every interval until ctx is canceled.
func repeat(ctx context.Context, interval time.Duration, f func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		f(ctx)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// sweep takes care of the sandboxes.
func (m *Manager) sweep(ctx context.Context) {
	if err := m.reconcile(ctx); err != nil {
		slog.Warn("find sandboxes", "error", err)
	} else {
		m.rebuilt.Store(true)
	}
	if err := m.reclaimJanitors(ctx); err != nil {
		slog.Warn("find leftover janitors", "error", err)
	}
	forEach(m.acquireKnown(), func(s *session) {
		defer m.release(s)
		if err := s.reclaim(ctx); err != nil {
			slog.Warn("reclaim sandbox", "session_key", s.key, "error", err)
		}
	})
}

// reclaim starts to suspend the session if it is time. It does not wait for
// the end, as that may include a checkpoint.
func (s *session) reclaim(ctx context.Context) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	now := s.m.config.Now()
	if s.sandbox == nil || s.op != nil || now.Before(s.suspendRetry) {
		return nil
	}
	idleTimeout := time.Duration(s.rec.IdleTimeoutSeconds) * time.Second
	switch {
	case now.Sub(s.sandbox.CreatedAt) >= s.m.config.Limits.SandboxLifetime:
		s.suspend(ctx, ReasonExpired)
	case now.Sub(s.lastActive) >= idleTimeout:
		s.suspend(ctx, ReasonIdle)
	}
	return nil
}

// suspend starts to stop the sandbox. Unsaved changes are saved before. If
// that fails, the sandbox stays, except when it has reached the end of its
// lifetime: it must not stay forever. It requires s.mu and that there is no
// operation.
func (s *session) suspend(ctx context.Context, reason string) *operation {
	limits := s.m.config.Limits
	return s.start(ctx, OpSuspend, "", limits.CheckpointTimeout+2*cleanupTimeout, func(ctx context.Context, opID string) (any, error) {
		if reason != ReasonPodLost {
			// Its own timeout leaves time to record the end.
			saveCtx, cancel := context.WithTimeout(ctx, limits.CheckpointTimeout)
			defer cancel()
			if _, err := s.checkpoint(saveCtx, opID, KindAuto, nil, 0); err != nil {
				if reason != ReasonExpired {
					return nil, fmt.Errorf("save the workspace before suspending: %w", err)
				}
				slog.Error("expired sandbox is stopped without saving it", "session_key", s.key, "error", err)
			}
		}
		err := s.appendState(ctx, opID, func(rec *SessionRecord) error {
			rec.Phase, rec.Reason = PhaseSuspended, reason
			rec.Clean = new(!s.snapshot().dirty)
			rec.SuspendedAt = new(s.m.config.Now().UTC())
			return nil
		}, func() {
			s.sandbox = nil
			s.dirty, s.baseCorrupt = false, false
		})
		if err != nil {
			return nil, err
		}
		// The session is suspended all the same; the next sweep tries again.
		if err := s.reap(ctx); err != nil {
			slog.Warn("clean up after suspending", "session_key", s.key, "error", err)
		}
		return struct{}{}, nil
	})
}

// collect goes through all sessions in the storage and deletes what is not
// needed any more.
func (m *Manager) collect(ctx context.Context) {
	// First, as it does not depend on the sessions.
	if err := m.collectSnapshots(ctx); err != nil {
		slog.Warn("delete expired snapshots", "error", err)
	}
	namespaces, err := m.config.States.ListNamespaces(ctx)
	if err != nil {
		slog.Warn("list namespaces", "error", err)
		return
	}
	for _, namespace := range namespaces {
		ids, err := m.config.States.ListSessions(ctx, namespace)
		if err != nil {
			slog.Warn("list sessions", "namespace", namespace, "error", err)
			continue
		}
		forEach(ids, func(id string) {
			if ctx.Err() != nil {
				return
			}
			if err := m.collectSession(ctx, namespace, id); err != nil {
				slog.Warn("delete expired data", "session_key", SessionKey(namespace, id), "error", err)
			}
		})
	}
}

func (m *Manager) collectSession(ctx context.Context, namespace, id string) error {
	s, err := m.acquire(namespace, id)
	if err != nil {
		return err
	}
	defer m.release(s)
	if err := s.lock(ctx); err != nil {
		return err
	}
	if s.op != nil {
		s.mu.Unlock()
		return nil // next time
	}
	if s.expired() {
		op, err := s.destroy(ctx, 0)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		_, err = wait[struct{}](ctx, op)
		return err
	}
	s.mu.Unlock()
	return s.collectGarbage(ctx)
}

// expired tells whether all data has to go, also if that was interrupted
// before. It requires s.mu.
func (s *session) expired() bool {
	if s.rec == nil {
		return false
	}
	until := s.rec.RetainUntil
	return s.rec.Phase == PhasePurging ||
		s.rec.Phase == PhaseDestroyed && until != nil && !s.m.config.Now().Before(*until)
}

// collectGarbage deletes superseded state records and chunks without a
// manifest. The session may be used meanwhile, so what is garbage is decided
// for each object right before it is deleted. A chunk that is unused at a moment
// without an operation or a pending write stays so, because every operation uses
// new names, and takes over only chunks that are in use.
func (s *session) collectGarbage(ctx context.Context) error {
	config := &s.m.config
	prefix := SessionPrefix(s.name.namespace, s.name.id)
	objects, err := config.Objects.List(ctx, prefix)
	if err != nil {
		return fmt.Errorf("hakoniwa: list objects: %w", err)
	}
	now := config.Now()
	oldRevs := map[int64]bool{}
	var errs []error
	for _, object := range objects {
		name := strings.TrimPrefix(object.Key, prefix)
		age := now.Sub(object.LastModified)
		if rev, ok := parseStatePath(name); ok {
			oldRevs[rev] = age > revisionRetention
			continue
		}
		if chunk, _ := path.Match(chunkPattern, name); !chunk || age <= chunkGrace {
			continue
		}
		latest, idle, err := s.settled(ctx)
		if err != nil || !idle {
			return errors.Join(append(errs, err)...)
		}
		if latest.uses(name) {
			continue
		}
		if latest.rec == nil {
			if err := s.checkNoGenerations(ctx); err != nil {
				return errors.Join(append(errs, err)...)
			}
		}
		if err := config.Objects.Delete(ctx, object.Key); err != nil {
			errs = append(errs, fmt.Errorf("hakoniwa: delete chunk: %w", err))
		}
	}
	return errors.Join(append(errs, s.deleteRevisions(ctx, oldRevs))...)
}

// settled returns the latest contents and whether no operation is in progress.
func (s *session) settled(ctx context.Context) (latest contents, idle bool, err error) {
	if err := s.lock(ctx); err != nil {
		return contents{}, false, err
	}
	defer s.mu.Unlock()
	return s.contents, s.op == nil, nil
}

// uses tells whether a generation has a chunk at path.
func (c contents) uses(path string) bool {
	return slices.ContainsFunc(c.manifests, func(m *Manifest) bool {
		for chunk := range m.chunks() {
			if chunk.Path == path {
				return true
			}
		}
		return false
	})
}

// checkNoGenerations is for sessions without a state record, whose manifests
// are not loaded. There should be none, so if there are, something is wrong and
// nothing must be deleted.
func (s *session) checkNoGenerations(ctx context.Context) error {
	manifests, err := s.m.config.States.ListGenerations(ctx, s.name.namespace, s.name.id)
	if err != nil {
		return fmt.Errorf("hakoniwa: load generations: %w", err)
	}
	if len(manifests) > 0 {
		return errors.New("hakoniwa: there are generations but no state record")
	}
	return nil
}

// deleteRevisions deletes superseded state records. old has the revisions that
// were found, and whether they are old enough.
func (s *session) deleteRevisions(ctx context.Context, old map[int64]bool) error {
	latest, idle, err := s.settled(ctx)
	if err != nil || !idle || latest.rec == nil {
		return err
	}
	var beforeRev int64
	for rev, isOld := range old {
		if isOld && rev < latest.rec.Rev {
			beforeRev = max(beforeRev, rev+1)
		}
	}
	if beforeRev == 0 {
		return nil
	}
	if err := s.m.config.States.DeleteRevisions(ctx, s.name.namespace, s.name.id, beforeRev); err != nil {
		return fmt.Errorf("hakoniwa: delete state records: %w", err)
	}
	return nil
}
