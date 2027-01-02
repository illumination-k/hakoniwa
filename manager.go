package hakoniwa

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Config configures a Manager. Limits and what follows it have defaults.
type Config struct {
	States  StateStore
	Objects ObjectStore
	Runtime Runtime
	// Secret is what Pod tokens are derived from. It must be random, at least
	// 32 bytes long, and stay the same as long as sandboxes exist.
	Secret []byte
	// Writer names this process in state records, for diagnosis only.
	Writer string
	Limits Limits
	// Shared is set if the Runtime gives sandboxes a shared volume, and nil
	// otherwise. States and Runtime then need more than their interfaces; see
	// SharedConfig.
	Shared *SharedConfig
	// SnapshotRetention is how long the snapshots of SharedConfig are kept (30
	// days). They also expire without Shared, as there may be some from before.
	SnapshotRetention time.Duration

	// SweepInterval (1 min) is how often Run looks for lost, idle and orphaned
	// sandboxes, and CollectInterval (1 h) how often it goes through the
	// storage to delete what has expired.
	SweepInterval   time.Duration
	CollectInterval time.Duration
	// Now is the clock that decides what is idle or expired (time.Now).
	Now func() time.Time
}

// Manager runs the operations on sessions. There must be only one Manager per
// StateStore. If it finds another writer it stops for good: everything fails
// with ErrFenced from then on.
//
// An operation goes on when the context of the call that started it is
// canceled; only the wait ends. Get reports its progress and outcome.
type Manager struct {
	config Config

	// running is canceled, with an ErrFenced as the cause, to stop for good.
	running context.Context
	stop    context.CancelCauseFunc

	// rebuilt is set once the sandboxes that existed before have been matched
	// with their sessions.
	rebuilt atomic.Bool
	// orphans tells when sandboxes without a state record were first seen, by
	// UID. Only reconcile uses it, which never runs twice at the same time.
	orphans map[string]time.Time
	// janitors has the names of the janitors that are starting or working. Others
	// are left over from an earlier Manager.
	janitorsMu sync.Mutex
	janitors   map[string]struct{}
	// takeoverTimeout is the constant of that name except in tests.
	takeoverTimeout time.Duration

	// starting has the sessions that are being created, from before they are
	// counted until their sandbox shows up in the list or failed.
	startingMu sync.Mutex
	starting   map[sessionName]struct{}

	mu sync.Mutex
	// sessions has an entry for every session known to exist or in use.
	sessions map[sessionName]*session
}

type sessionName struct{ namespace, id string }

// New returns a Manager. Run must be called for background work and for List.
func New(config Config) (*Manager, error) {
	switch {
	case config.States == nil || config.Objects == nil || config.Runtime == nil:
		return nil, fmt.Errorf("%w: States, Objects and Runtime are required", ErrInvalidArgument)
	case len(config.Secret) < 32:
		return nil, fmt.Errorf("%w: Secret is shorter than 32 bytes", ErrInvalidArgument)
	case config.Writer == "":
		return nil, fmt.Errorf("%w: Writer is required", ErrInvalidArgument)
	case config.SnapshotRetention < 0:
		return nil, fmt.Errorf("%w: SnapshotRetention is negative", ErrInvalidArgument)
	}
	config.Limits = config.Limits.WithDefaults()
	if config.Shared != nil {
		shared, err := config.Shared.complete(config)
		if err != nil {
			return nil, err
		}
		config.Shared = shared
	}
	config.SnapshotRetention = cmp.Or(config.SnapshotRetention, 30*24*time.Hour)
	config.SweepInterval = cmp.Or(config.SweepInterval, time.Minute)
	config.CollectInterval = cmp.Or(config.CollectInterval, time.Hour)
	if config.Now == nil {
		config.Now = time.Now
	}
	running, stop := context.WithCancelCause(context.Background())
	return &Manager{
		config:          config,
		running:         running,
		stop:            stop,
		takeoverTimeout: takeoverTimeout,
		starting:        map[sessionName]struct{}{},
		janitors:        map[string]struct{}{},
		sessions:        map[sessionName]*session{},
	}, nil
}

// Ready tells whether the Manager is running and knows all sandboxes, so that
// List works.
func (m *Manager) Ready() bool { return m.rebuilt.Load() && m.fenced() == nil }

// Stop ends the Manager for good: operations in progress are canceled, and
// everything fails with ErrFenced from then on. It is for a host that is not the
// only writer any more. It does not wait, and a write that was already sent may
// still arrive.
func (m *Manager) Stop() { m.stop(fmt.Errorf("%w: the Manager was stopped", ErrFenced)) }

// fence stops the Manager because of a write that another writer won.
func (m *Manager) fence(conflict error) error {
	m.stop(fmt.Errorf("%w: %w", ErrFenced, conflict))
	return m.fenced()
}

// fenced returns an ErrFenced once the Manager has stopped.
func (m *Manager) fenced() error { return context.Cause(m.running) }

// acquire returns the session, which may turn out not to exist. The caller
// must release it.
func (m *Manager) acquire(namespace, id string) (*session, error) {
	if err := errors.Join(ValidateNamespace(namespace), ValidateSessionID(id)); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	name := sessionName{namespace, id}
	s := m.sessions[name]
	if s == nil {
		s = &session{m: m, name: name, key: SessionKey(namespace, id)}
		m.sessions[name] = s
	}
	s.refs.Add(1)
	return s, nil
}

// acquireKnown acquires every session in memory.
func (m *Manager) acquireKnown() []*session {
	m.mu.Lock()
	defer m.mu.Unlock()
	known := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		s.refs.Add(1)
		known = append(known, s)
	}
	return known
}

// release forgets the session if nobody uses it and it does not exist.
func (m *Manager) release(s *session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.refs.Add(-1) > 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil && s.pending == nil {
		delete(m.sessions, s.name)
	}
}
