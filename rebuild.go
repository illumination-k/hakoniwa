package hakoniwa

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"
)

// maxParallel bounds how many sessions background work handles at once.
const maxParallel = 10

func forEach[T any](items []T, f func(T)) { forEachOf(maxParallel, items, f) }

// forEachOf handles up to parallel items at once.
func forEachOf[T any](parallel int, items []T, f func(T)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, parallel)
	for _, item := range items {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			f(item)
		})
	}
	wg.Wait()
}

// reconcile compares the sandboxes that exist with those that should. The
// first time, this is what rebuilds the state of an earlier Manager: sessions
// that have a sandbox are loaded, which takes over the active one. Sessions
// without one are loaded when they are used.
//
// An error means that the comparison was not possible. Problems with single
// sessions are only logged, as the next time may be better.
func (m *Manager) reconcile(ctx context.Context) error {
	if err := m.fenced(); err != nil {
		return err
	}
	// This must come before the list: what was there already and is not in the
	// list is gone, while a later sandbox may just have been missed.
	known := m.acquireKnown()
	defer func() {
		for _, s := range known {
			m.release(s)
		}
	}()
	expected := map[*session]*SandboxRef{}
	names := map[string]sessionName{}
	for _, s := range known {
		names[s.key] = s.name
		if ref := s.snapshot().sandbox; ref != nil {
			expected[s] = ref
		}
	}

	all, err := m.config.Runtime.ListSandboxes(ctx)
	if err != nil {
		return fmt.Errorf("hakoniwa: list sandboxes: %w", err)
	}
	byKey := map[string][]*SandboxRef{}
	for _, ref := range all {
		byKey[ref.SessionKey] = append(byKey[ref.SessionKey], ref)
	}
	if err := m.findNames(ctx, byKey, names); err != nil {
		return err
	}
	recordLost(ctx, expected, all)
	strays, orphans := m.findAllStrays(ctx, names, byKey)
	due := m.dueOrphans(orphans)
	if len(orphans) >= orphanAlarm && 2*len(orphans) > len(all) {
		slog.Error("most sandboxes have no state record: nothing is deleted, as the state store may be the wrong one",
			"orphans", len(orphans), "sandboxes", len(all))
		return nil
	}
	m.deleteStrays(ctx, append(strays, due...))
	return nil
}

// recordLost suspends the sessions whose expected sandbox is not running.
func recordLost(ctx context.Context, expected map[*session]*SandboxRef, all []*SandboxRef) {
	running := map[string]bool{}
	for _, ref := range all {
		if !ref.Stopped {
			running[ref.UID] = true
		}
	}
	lost := make([]*session, 0, len(expected))
	for s, ref := range expected {
		if !running[ref.UID] {
			lost = append(lost, s)
		}
	}
	forEach(lost, func(s *session) {
		if err := s.markLost(ctx, expected[s]); err != nil {
			slog.Warn("record lost sandbox", "session_key", s.key, "error", err)
		}
	})
}

// findAllStrays is findStrays for all session keys. Those it fails for are
// left out.
func (m *Manager) findAllStrays(ctx context.Context, names map[string]sessionName, byKey map[string][]*SandboxRef) (strays, orphans []*SandboxRef) {
	var mu sync.Mutex
	forEach(slices.Collect(maps.Keys(byKey)), func(key string) {
		found, orphaned, err := m.findStrays(ctx, names, key, byKey[key])
		if err != nil {
			slog.Warn("match sandboxes with their session", "session_key", key, "error", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if orphaned {
			orphans = append(orphans, found...)
		} else {
			strays = append(strays, found...)
		}
	})
	return strays, orphans
}

func (m *Manager) deleteStrays(ctx context.Context, strays []*SandboxRef) {
	forEach(strays, func(ref *SandboxRef) {
		if m.fenced() != nil {
			return // it may belong to the other writer
		}
		slog.Info("delete stray sandbox", "session_key", ref.SessionKey, "epoch", ref.Epoch)
		if err := m.config.Runtime.DeleteSandbox(ctx, ref); err != nil {
			slog.Warn("delete stray sandbox", "session_key", ref.SessionKey, "epoch", ref.Epoch, "error", err)
		}
	})
}

// dueOrphans returns the orphans that were first seen long enough ago, and
// forgets those that are not among them any more.
func (m *Manager) dueOrphans(orphans []*SandboxRef) []*SandboxRef {
	now := m.config.Now()
	seen := make(map[string]time.Time, len(orphans))
	var due []*SandboxRef
	for _, ref := range orphans {
		first, ok := m.orphans[ref.UID]
		if !ok {
			first = now
			slog.Warn("sandbox without a state record", "session_key", ref.SessionKey, "epoch", ref.Epoch)
		}
		seen[ref.UID] = first
		if now.Sub(first) >= orphanGrace {
			due = append(due, ref)
		}
	}
	m.orphans = seen
	return due
}

// findNames completes names, by session key, for sandboxes of sessions that
// are not in memory. Sandboxes do not tell the ID, so it takes a list of the
// sessions in their namespace. That only reads names, not state records. As a
// session is recorded before it gets a sandbox, those that are not found do
// not exist.
func (m *Manager) findNames(ctx context.Context, byKey map[string][]*SandboxRef, names map[string]sessionName) error {
	listed := map[string]bool{}
	for key, refs := range byKey {
		namespace := refs[0].Namespace
		if _, ok := names[key]; ok || listed[namespace] || ValidateNamespace(namespace) != nil {
			continue
		}
		listed[namespace] = true
		ids, err := m.config.States.ListSessions(ctx, namespace)
		if err != nil {
			return fmt.Errorf("hakoniwa: list sessions: %w", err)
		}
		for _, id := range ids {
			names[SessionKey(namespace, id)] = sessionName{namespace, id}
		}
	}
	return nil
}

// findStrays returns which sandboxes with a session key are not the active one.
// They are orphans if there is no such session.
func (m *Manager) findStrays(ctx context.Context, names map[string]sessionName, key string, refs []*SandboxRef) (strays []*SandboxRef, orphaned bool, err error) {
	name, ok := names[key]
	if !ok {
		return refs, true, nil
	}
	s, err := m.acquire(name.namespace, name.id)
	if err != nil {
		return nil, false, err
	}
	defer m.release(s)
	if err := s.lock(ctx); err != nil {
		return nil, false, err
	}
	defer s.mu.Unlock()
	if s.op != nil {
		return nil, false, nil // it may be about to use one of them
	}
	if s.rec == nil {
		return refs, true, nil
	}
	// Epochs are never reused, so from here on no operation can make any of
	// these active, whatever starts meanwhile.
	for _, ref := range refs {
		if s.sandbox == nil || ref.Epoch != s.sandbox.Epoch {
			strays = append(strays, ref)
		}
	}
	return strays, false, nil
}

// markLost suspends the session because ref is gone, unless it has another
// sandbox by now.
func (s *session) markLost(ctx context.Context, ref *SandboxRef) error {
	err := s.lockAfter(ctx, func(op *operation) bool {
		if s.sandbox != ref || op.typ != OpExec {
			return false
		}
		// It could otherwise take until its timeout to notice.
		op.cancel(fmt.Errorf("%w: it is gone", ErrSandboxUnavailable))
		return true
	})
	if err != nil {
		return err
	}
	// Other operations fail soon or bring a new sandbox.
	if s.sandbox != ref || s.op != nil {
		s.mu.Unlock()
		return nil
	}
	op := s.suspend(ctx, ReasonPodLost)
	s.mu.Unlock()
	_, err = wait[struct{}](ctx, op)
	return err
}
