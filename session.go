package hakoniwa

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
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

// Session describes a session at one moment.
type Session struct {
	Namespace string
	ID        string
	// Incarnation changes when a session is recreated after its data was
	// deleted.
	Incarnation string
	State       State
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

// OperationType names an operation.
type OperationType string

// Operation types.
const (
	OpEnsure     OperationType = "ensure"
	OpExec       OperationType = "exec"
	OpCheckpoint OperationType = "checkpoint"
	OpRestore    OperationType = "restore"
	OpDestroy    OperationType = "destroy"
	// OpSuspend is started by the Manager itself.
	OpSuspend OperationType = "suspend"
)

// OperationStatus is the progress of an operation.
type OperationStatus string

// Operation statuses.
const (
	OpRunning   OperationStatus = "running"
	OpSucceeded OperationStatus = "succeeded"
	OpFailed    OperationStatus = "failed"
)

// Operation describes an operation on a session.
type Operation struct {
	ID     string
	Type   OperationType
	Status OperationStatus
	// Err is set for failed operations.
	Err error
}

// operation is an operation in progress. A session has at most one, which is
// what serializes them.
type operation struct {
	id     string
	typ    OperationType
	target string // tells whether another call wants the same thing
	cancel context.CancelCauseFunc

	done   chan struct{} // closed once the fields below are final
	result any
	err    error
}

// wait returns the result of an operation, or an error once ctx is canceled.
// The operation itself goes on in that case.
func wait[T any](ctx context.Context, op *operation) (T, error) {
	var none T
	select {
	case <-op.done:
	case <-ctx.Done():
		return none, ctx.Err()
	}
	if op.err != nil {
		return none, op.err
	}
	result, ok := op.result.(T)
	if !ok {
		return none, fmt.Errorf("hakoniwa: operation %s returned %T", op.typ, op.result)
	}
	return result, nil
}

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

// contents is what operations work with. What the fields refer to is never
// modified, only replaced, so a copy is a consistent snapshot.
type contents struct {
	rec       *SessionRecord // nil if the session does not exist
	manifests []*Manifest    // ascending
	sandbox   *SandboxRef    // the one of rec.EpochActive, if active
	// dirty tells whether the workspace may differ from the head.
	dirty bool
}

func (c contents) gens() []int64 {
	gens := make([]int64, len(c.manifests))
	for i, m := range c.manifests {
		gens[i] = m.Gen
	}
	return gens
}

func (c contents) head() int64 { return c.rec.HeadBase.Head(c.gens()) }

func (c contents) nextGen() int64 { return c.rec.HeadBase.NextGen(c.gens()) }

// manifest returns nil if there is no such generation.
func (c contents) manifest(gen int64) *Manifest {
	for _, m := range c.manifests {
		if m.Gen == gen {
			return m
		}
	}
	return nil
}

func (s *session) snapshot() contents {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.contents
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

func (s *session) sync(ctx context.Context) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	if err := s.load(ctx); err != nil {
		return err
	}
	return s.settle(ctx)
}

// load reads the session unless that was done before. It requires s.writing.
func (s *session) load(ctx context.Context) error {
	if err := s.m.fenced(); err != nil || s.loaded {
		return err
	}
	rec, err := s.m.config.States.LoadState(ctx, s.name.namespace, s.name.id)
	if errors.Is(err, ErrNotFound) {
		s.loaded = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("hakoniwa: load session: %w", err)
	}
	manifests, err := s.m.config.States.ListGenerations(ctx, s.name.namespace, s.name.id)
	if err != nil {
		return fmt.Errorf("hakoniwa: load generations: %w", err)
	}
	var sandbox *SandboxRef
	var execID string
	reachable := true
	if rec.Phase == PhaseActive {
		sandboxes, err := s.sandboxes(ctx)
		if err != nil {
			return err
		}
		for _, ref := range sandboxes {
			if ref.Epoch == rec.EpochActive && !ref.Stopped {
				sandbox = ref
			}
		}
		if sandbox == nil {
			// This follows from what is stored, so there is no need to store it
			// now. The next write does.
			lost := *rec
			lost.Phase, lost.Reason = PhaseSuspended, ReasonPodLost
			lost.Clean, lost.SuspendedAt = new(false), new(s.m.config.Now().UTC())
			rec = &lost
		} else if execID, reachable, err = s.takeOver(ctx, sandbox); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// What ran in the sandbox before is not known, so assume changes.
	s.contents = contents{rec: rec, manifests: manifests, sandbox: sandbox, dirty: sandbox != nil}
	s.lastActive = s.m.config.Now()
	s.loaded = true
	switch {
	case !reachable:
		// This must be stored: the sandbox may still come back.
		s.suspend(ctx, ReasonPodLost)
	case execID != "":
		s.followExec(ctx, execID)
	}
	return nil
}

// write is a durable write. send may be called several times and must write
// the same thing each time; apply then brings the session up to date and is
// called with s.mu locked.
type write struct {
	send  func(context.Context) error
	apply func()
}

// commit does a durable write. On an error other than ErrFenced it may still
// have happened, for example if only the response was lost. It then stays
// pending, and nothing else happens to the session until it is repeated
// successfully: a new write in its place could be mistaken for that of another
// writer, and so could the lost one if it arrives late.
func (s *session) commit(ctx context.Context, prepare func(contents) (*write, error)) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	if err := s.settle(ctx); err != nil {
		return err
	}
	w, err := prepare(s.snapshot())
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pending = w
	s.mu.Unlock()
	return s.settle(ctx)
}

// settle completes the pending write, if any. It requires s.writing.
func (s *session) settle(ctx context.Context) error {
	if err := s.m.fenced(); err != nil {
		return err
	}
	s.mu.Lock()
	w := s.pending
	s.mu.Unlock()
	if w == nil {
		return nil
	}
	err := w.send(ctx)
	if errors.Is(err, ErrConflict) {
		return s.m.fence(err)
	}
	if err != nil {
		return fmt.Errorf("hakoniwa: outcome of write is unknown: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w.apply()
	s.pending = nil
	return nil
}

// appendState writes the next state record. update changes a copy of the
// current one and must replace maps instead of modifying them. apply may be
// nil.
func (s *session) appendState(ctx context.Context, opID string, update func(*SessionRecord) error, apply func()) error {
	return s.commit(ctx, func(current contents) (*write, error) {
		next := SessionRecord{Format: StateFormat, Namespace: s.name.namespace, SessionID: s.name.id}
		if current.rec != nil {
			next = *current.rec
		}
		next.Rev++
		next.OpID = opID
		next.Writer = s.m.config.Writer
		if err := update(&next); err != nil {
			return nil, err
		}
		return &write{
			send: func(ctx context.Context) error {
				return s.m.config.States.AppendState(ctx, s.name.namespace, s.name.id, &next)
			},
			apply: func() {
				s.rec = &next
				if apply != nil {
					apply()
				}
			},
		}, nil
	})
}

// start begins an operation. It requires s.mu and that there is none. f must
// not assume that the context it gets has the deadline of ctx.
func (s *session) start(ctx context.Context, typ OperationType, target string, timeout time.Duration, f func(ctx context.Context, opID string) (any, error)) *operation {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	op := &operation{id: newID(opIDPrefix), typ: typ, target: target, cancel: cancel, done: make(chan struct{})}
	s.op = op
	s.refs.Add(1)
	go func() {
		defer s.m.release(s)
		defer cancel(nil)
		defer context.AfterFunc(s.m.running, func() { cancel(s.m.fenced()) })()
		timeoutCtx, cancelTimeout := context.WithTimeout(ctx, timeout)
		defer cancelTimeout()
		result, err := f(timeoutCtx, op.id)
		if cause := context.Cause(timeoutCtx); err != nil && cause != nil && !errors.Is(err, cause) {
			err = fmt.Errorf("%w: %w", cause, err)
		}
		s.end(op, result, err)
	}()
	return op
}

func (s *session) end(op *operation, result any, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op.result, op.err = result, err
	s.op = nil
	s.lastOp = &Operation{ID: op.id, Type: op.typ, Status: OpSucceeded}
	if err != nil {
		s.lastOp.Status, s.lastOp.Err = OpFailed, err
	}
	if op.typ != OpSuspend {
		s.lastActive = s.m.config.Now()
	} else if err != nil {
		s.suspendRetry = s.m.config.Now().Add(suspendRetryInterval)
	}
	close(op.done)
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

// agent returns a client for the agent in a sandbox of this session.
func (s *session) agent(ref *SandboxRef) (*agentapi.Client, error) {
	client, baseURL, err := s.m.config.Runtime.AgentClient(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSandboxUnavailable, err)
	}
	return agentapi.NewClient(client, baseURL, agentapi.Credentials{
		Token:      PodToken(s.m.config.Secret, s.key, ref.Epoch),
		SessionKey: s.key,
		Epoch:      ref.Epoch,
	}), nil
}

// agentError maps errors of agentapi.Client to those of this package.
func agentError(err error) error {
	failure, ok := errors.AsType[*agentapi.Error](err)
	if !ok {
		return fmt.Errorf("%w: %w", ErrSandboxUnavailable, err)
	}
	kinds := map[agentapi.ErrorCode]error{
		agentapi.CodeBadRequest:   ErrInvalidArgument,
		agentapi.CodeBusy:         ErrSessionBusy,
		agentapi.CodeNotQuiescent: ErrNotQuiescent,
		agentapi.CodeTooLarge:     ErrQuotaExceeded,
		agentapi.CodeCorrupt:      ErrGenerationCorrupt,
		// It is the agent of another sandbox, or has another secret.
		agentapi.CodeUnauthorized: ErrSandboxUnavailable,
	}
	if kind := kinds[failure.Code]; kind != nil {
		return fmt.Errorf("%w: %w", kind, err)
	}
	return fmt.Errorf("hakoniwa: %w", err)
}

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
