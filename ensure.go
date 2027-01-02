package hakoniwa

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// EnsureRequest describes the session that the caller wants to have.
type EnsureRequest struct {
	// Spec must be the same in every call. Its template defaults to "default".
	Spec SessionSpec
	// Labels replaces the labels, and IdleTimeoutSeconds (Limits.MinIdleTimeout
	// to 14400, 1800 for new sessions) the timeout. Nil and 0 keep what there
	// is.
	Labels             map[string]string
	IdleTimeoutSeconds int64
	// Reattach allows bringing back a destroyed session from its head. This is
	// not the default, as the data may belong to an earlier task.
	Reattach bool
}

// EnsureOutcome tells what Ensure did.
type EnsureOutcome string

// Ensure outcomes.
const (
	OutcomeCreated    EnsureOutcome = "created"
	OutcomeResumed    EnsureOutcome = "resumed"
	OutcomeUnchanged  EnsureOutcome = "unchanged"
	OutcomeReattached EnsureOutcome = "reattached"
)

// EnsureResult is the session and how it got there.
type EnsureResult struct {
	Session *Session
	Outcome EnsureOutcome
}

// defaultTemplate is the only one so far.
const defaultTemplate = "default"

var envNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// validateSize bounds what ends up in every state record.
func validateSize(what string, m map[string]string, maxCount, maxBytes int) error {
	size := 0
	for name, value := range m {
		size += len(name) + len(value)
	}
	if len(m) > maxCount || size > maxBytes {
		return fmt.Errorf("%w: %s has %d entries and %d bytes, the limits are %d and %d", ErrInvalidArgument, what, len(m), size, maxCount, maxBytes)
	}
	return nil
}

// validateEnv refuses what no process could get, and bounds the rest.
func validateEnv(env map[string]string) error {
	if err := validateSize("environment", env, maxEnvCount, maxEnvBytes); err != nil {
		return err
	}
	for name, value := range env {
		if !envNamePattern.MatchString(name) || strings.ContainsRune(value, 0) {
			return fmt.Errorf("%w: environment variable %q", ErrInvalidArgument, name)
		}
	}
	return nil
}

// validateSpecEnv also refuses the variables of the agent. By the time a Runtime
// would notice any of this, the session exists and its spec cannot be changed
// anymore.
func validateSpecEnv(env map[string]string) error {
	for name := range env {
		if strings.HasPrefix(name, agentapi.EnvPrefix) {
			return fmt.Errorf("%w: environment variable %q is reserved", ErrInvalidArgument, name)
		}
	}
	return validateEnv(env)
}

// Ensure makes the session ready: it creates it or resumes it from its head.
// It is idempotent and cheap for a session that is ready. It never loses
// changes silently: if resuming would, it fails with ErrRollbackRequired.
func (m *Manager) Ensure(ctx context.Context, namespace, id string, req EnsureRequest) (*EnsureResult, error) {
	if t := req.IdleTimeoutSeconds; t != 0 && (t < int64(m.config.Limits.MinIdleTimeout/time.Second) || t > maxIdleTimeoutSeconds) {
		return nil, fmt.Errorf("%w: idle timeout of %d seconds", ErrInvalidArgument, t)
	}
	if err := validateSpecEnv(req.Spec.Env); err != nil {
		return nil, err
	}
	if err := validateSize("labels", req.Labels, maxLabelCount, maxLabelBytes); err != nil {
		return nil, err
	}
	// The caller keeps its maps.
	req.Spec = SessionSpec{Template: cmp.Or(req.Spec.Template, defaultTemplate), Env: maps.Clone(req.Spec.Env)}
	req.Labels = maps.Clone(req.Labels)

	s, err := m.acquire(namespace, id)
	if err != nil {
		return nil, err
	}
	defer m.release(s)
	// What is being suspended looks ready but is about to need a resume.
	err = s.lockAfter(ctx, func(op *operation) bool { return op.typ == OpSuspend })
	if err != nil {
		return nil, err
	}
	op, err := s.ensure(ctx, req)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	outcome := OutcomeUnchanged
	if op != nil {
		if outcome, err = waitReady(ctx, op); err != nil {
			return nil, err
		}
	}
	if err := s.applySettings(ctx, req); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		return nil, ErrNotFound // destroyed by another call meanwhile
	}
	return &EnsureResult{Session: s.describe(), Outcome: outcome}, nil
}

// ensure starts the operation that is needed, or returns the one in progress
// that leads to a ready session, or nil if the session is ready. It requires
// s.mu.
func (s *session) ensure(ctx context.Context, req EnsureRequest) (*operation, error) {
	if s.provisioning() {
		return s.op, nil
	}
	if s.rec == nil {
		if req.Spec.Template != defaultTemplate {
			return nil, fmt.Errorf("%w: template %q does not exist", ErrInvalidArgument, req.Spec.Template)
		}
		return s.startEnsure(ctx, req, OutcomeCreated), nil
	}
	if err := s.exists(); err != nil && (!req.Reattach || !errors.Is(err, ErrSessionDestroyed)) {
		return nil, err
	}
	if s.op != nil && s.op.typ == OpDestroy {
		return nil, s.idle()
	}
	if !sameSpec(s.rec.Spec, req.Spec) {
		return nil, ErrSpecConflict
	}
	switch {
	case s.rec.Phase == PhaseActive:
		s.lastActive = s.m.config.Now()
		return nil, nil
	case s.rec.Phase == PhaseDestroyed:
		return s.startEnsure(ctx, req, OutcomeReattached), nil
	case !s.clean():
		return nil, s.suspended(ErrRollbackRequired)
	case s.rec.EpochActive == 0:
		// An earlier attempt to create it failed.
		return s.startEnsure(ctx, req, OutcomeCreated), nil
	default:
		return s.startEnsure(ctx, req, OutcomeResumed), nil
	}
}

func (s *session) startEnsure(ctx context.Context, req EnsureRequest, outcome EnsureOutcome) *operation {
	var head int64
	if s.rec != nil {
		head = s.head()
	}
	limits := s.m.config.Limits
	return s.start(ctx, OpEnsure, "", limits.StartTimeout+limits.RestoreTimeout, func(ctx context.Context, opID string) (any, error) {
		err := s.provision(ctx, opID, head, func(rec *SessionRecord) {
			if rec.Phase == "" {
				// A crash from here on leaves the session as if the start had
				// failed: there is nothing to lose, so Ensure tries again.
				rec.Phase, rec.Reason, rec.Clean = PhaseSuspended, ReasonStartFailed, new(true)
				rec.Incarnation = newID("")
				rec.Spec = req.Spec
				rec.IdleTimeoutSeconds = defaultIdleTimeoutSeconds
				rec.CreatedAt = s.m.config.Now().UTC()
				rec.SuspendedAt = new(rec.CreatedAt)
			}
			req.updateSettings(rec)
		})
		return outcome, err
	})
}

// admit checks Limits.Sandboxes for a session that is to get a sandbox. started
// must be called once its sandbox is in the list or will not be.
func (m *Manager) admit(ctx context.Context, s *session) (started func(), err error) {
	m.startingMu.Lock()
	defer m.startingMu.Unlock()
	all, err := m.config.Runtime.ListSandboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("hakoniwa: list sandboxes: %w", err)
	}
	// A session counts once even while its sandbox is being replaced.
	running := map[string]struct{}{}
	for _, ref := range all {
		if ref.Namespace == s.name.namespace && !ref.Stopped {
			running[ref.SessionKey] = struct{}{}
		}
	}
	for name := range m.starting {
		if name.namespace == s.name.namespace {
			running[SessionKey(name.namespace, name.id)] = struct{}{}
		}
	}
	delete(running, s.key)
	if limit := m.config.Limits.Sandboxes; len(running) >= limit {
		return nil, &TooManySandboxesError{Limit: limit, Current: len(running)}
	}
	m.starting[s.name] = struct{}{}
	return func() {
		m.startingMu.Lock()
		defer m.startingMu.Unlock()
		delete(m.starting, s.name)
	}, nil
}

// waitReady waits for an operation that leads to a ready session, which may
// be a Restore by someone else.
func waitReady(ctx context.Context, op *operation) (EnsureOutcome, error) {
	if op.typ == OpEnsure {
		return wait[EnsureOutcome](ctx, op)
	}
	_, err := wait[*CheckpointResult](ctx, op)
	return OutcomeResumed, err
}

func sameSpec(a, b SessionSpec) bool {
	return a.Template == b.Template && maps.Equal(a.Env, b.Env)
}

// changesSettings tells whether updateSettings would change rec.
func (r *EnsureRequest) changesSettings(rec *SessionRecord) bool {
	return r.Labels != nil && !maps.Equal(r.Labels, rec.Labels) ||
		r.IdleTimeoutSeconds != 0 && r.IdleTimeoutSeconds != rec.IdleTimeoutSeconds
}

func (r *EnsureRequest) updateSettings(rec *SessionRecord) {
	if r.Labels != nil {
		rec.Labels = r.Labels
	}
	rec.IdleTimeoutSeconds = cmp.Or(r.IdleTimeoutSeconds, rec.IdleTimeoutSeconds)
}

// applySettings stores changed settings of a ready session. It may run while
// an operation is in progress. After joining an operation, it is also where a
// different spec is noticed.
func (s *session) applySettings(ctx context.Context, req EnsureRequest) error {
	check := func(rec *SessionRecord) error {
		switch {
		case rec == nil || rec.Phase != PhaseActive:
			return fmt.Errorf("%w: it was stopped again", ErrSessionBusy)
		case !sameSpec(rec.Spec, req.Spec):
			return ErrSpecConflict
		}
		return nil
	}
	rec := s.snapshot().rec
	if err := check(rec); err != nil || !req.changesSettings(rec) {
		return err
	}
	return s.appendState(ctx, newID(opIDPrefix), func(rec *SessionRecord) error {
		if err := check(rec); err != nil {
			return err
		}
		req.updateSettings(rec)
		return nil
	}, nil)
}

// provision starts a sandbox with the contents of a generation and makes it
// the active one. Until the last step nothing has changed for the session, and
// on failure nothing does. update changes the first record that is written.
func (s *session) provision(ctx context.Context, opID string, gen int64, update func(*SessionRecord)) error {
	started, err := s.m.admit(ctx, s)
	if err != nil {
		return err
	}
	defer started()
	// W1: an epoch is recorded before it is used, and never used again, so no
	// two sandboxes ever have the same name and token.
	err = s.appendState(ctx, opID, func(rec *SessionRecord) error {
		update(rec)
		rec.EpochIssued++
		return nil
	}, nil)
	if err != nil {
		return err
	}
	now := s.snapshot()
	ref, err := s.startSandbox(ctx, now, gen)
	if err != nil {
		if reapErr := s.reap(ctx); reapErr != nil {
			slog.Warn("clean up after failed start", "session_key", s.key, "error", reapErr)
		}
		return err
	}
	// W2: this is the switch. If its outcome is unknown, either sandbox may
	// turn out to be the active one, so both stay.
	err = s.appendState(ctx, opID, func(rec *SessionRecord) error {
		rec.Phase, rec.Reason, rec.Clean = PhaseActive, "", nil
		rec.EpochActive = ref.Epoch
		rec.HeadBase = HeadBase{Gen: gen, MaxGen: now.nextGen() - 1}
		rec.SuspendedAt, rec.DestroyedAt, rec.RetainUntil = nil, nil, nil
		return nil
	}, func() {
		s.sandbox = ref
		s.dirty = false
	})
	if err != nil {
		return err
	}
	// The switch stands even if the old sandbox cannot be deleted now.
	if err := s.reap(ctx); err != nil {
		slog.Warn("clean up after switch", "session_key", s.key, "error", err)
	}
	return nil
}

func (s *session) startSandbox(ctx context.Context, now contents, gen int64) (*SandboxRef, error) {
	config := &s.m.config
	manifest := now.manifest(gen)
	if manifest == nil && gen != 0 {
		return nil, fmt.Errorf("%w: %d", ErrGenerationNotFound, gen)
	}
	startCtx, cancel := context.WithTimeout(ctx, config.Limits.StartTimeout)
	defer cancel()
	epoch := now.rec.EpochIssued
	ref, err := config.Runtime.CreateSandbox(startCtx, SandboxSpec{
		Namespace:  s.name.namespace,
		SessionKey: s.key,
		Epoch:      epoch,
		Template:   now.rec.Spec.Template,
		Env:        maps.Clone(now.rec.Spec.Env),
		Token:      PodToken(config.Secret, s.key, epoch),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: start: %w", ErrSandboxUnavailable, err)
	}
	if manifest == nil {
		return ref, nil
	}
	agent, err := s.agent(ref)
	if err != nil {
		return nil, err
	}
	url, err := config.Objects.PresignGet(ctx, s.archiveKey(manifest), config.Limits.RestoreTimeout+presignMargin)
	if err != nil {
		return nil, fmt.Errorf("hakoniwa: presign download: %w", err)
	}
	err = agent.Restore(ctx, agentapi.RestoreRequest{
		URL:      url,
		SHA256:   manifest.Archive.SHA256,
		Bytes:    manifest.Archive.Bytes,
		MaxBytes: config.Limits.WorkspaceBytes,
		MaxFiles: config.Limits.WorkspaceFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("restore generation %d: %w", gen, agentError(err))
	}
	return ref, nil
}

func (s *session) archiveKey(m *Manifest) string {
	return SessionPrefix(s.name.namespace, s.name.id) + m.Archive.Path
}
