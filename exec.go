package hakoniwa

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// ExecRequest runs a command in the sandbox. Processes that it leaves behind
// are killed when it ends.
type ExecRequest struct {
	// ExecID makes the request idempotent: repeating it returns the result of
	// the first one. It is generated if empty.
	ExecID string
	// Command is an argv, not a shell line.
	Command []string
	// Cwd defaults to the workspace; a relative path is relative to it.
	Cwd string
	// Env adds to the environment of the session. The same limits apply.
	Env map[string]string
	// Stdin is limited to 1 MiB.
	Stdin []byte
	// TimeoutSeconds defaults to 300 and is at most 1800.
	TimeoutSeconds int64
}

// ExecStatus is the state of an exec.
type ExecStatus string

// Exec states. A command that ran to its end is completed whatever its exit
// code; failed means that it was never started.
const (
	ExecRunning   ExecStatus = "running"
	ExecCompleted ExecStatus = "completed"
	ExecTimedOut  ExecStatus = "timed_out"
	ExecFailed    ExecStatus = "failed"
)

// ExecResult describes an exec. Only ExecID, Status and StartedAt are set
// while it is running.
type ExecResult struct {
	ExecID string
	Status ExecStatus
	// ExitCode is set for completed execs. Death by signal n is 128+n.
	ExitCode *int
	// Error tells why the command could not be started.
	Error string
	// Stdout and Stderr are the last 1 MiB of each.
	Stdout          []byte
	Stderr          []byte
	StdoutTruncated bool
	StderrTruncated bool
	StartedAt       time.Time
	FinishedAt      *time.Time
}

func newExecResult(r *agentapi.ExecResult) *ExecResult {
	return &ExecResult{
		ExecID:          r.ExecID,
		Status:          ExecStatus(r.Status),
		ExitCode:        r.ExitCode,
		Error:           r.Error,
		Stdout:          r.Stdout,
		Stderr:          r.Stderr,
		StdoutTruncated: r.StdoutTruncated,
		StderrTruncated: r.StderrTruncated,
		StartedAt:       r.StartedAt,
		FinishedAt:      r.FinishedAt,
	}
}

// Exec runs a command and waits for its end. It does not resume a suspended
// session. After an ErrSandboxUnavailable the command may have run; repeat the
// request with the same ExecID to find out.
func (m *Manager) Exec(ctx context.Context, namespace, id string, req ExecRequest) (*ExecResult, error) {
	req.ExecID = cmp.Or(req.ExecID, newID("exec_"))
	agentReq := agentapi.ExecRequest(req)
	if err := agentReq.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if err := validateEnv(req.Env); err != nil {
		return nil, err
	}
	if strings.ContainsRune(req.Cwd, 0) {
		return nil, fmt.Errorf("%w: cwd contains a NUL byte", ErrInvalidArgument)
	}
	s, err := m.acquire(namespace, id)
	if err != nil {
		return nil, err
	}
	defer m.release(s)
	if err = s.lock(ctx); err != nil {
		return nil, err
	}
	op, err := s.exec(ctx, agentReq)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return wait[*ExecResult](ctx, op)
}

// exec starts the command or returns the operation that already runs it. It
// requires s.mu.
func (s *session) exec(ctx context.Context, req agentapi.ExecRequest) (*operation, error) {
	if s.op != nil && s.op.typ == OpExec && s.op.target == req.ExecID {
		return s.op, nil
	}
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := s.idle(); err != nil {
		return nil, err
	}
	agent, err := s.agent(s.sandbox)
	if err != nil {
		return nil, err
	}
	s.dirty = true
	return s.start(ctx, OpExec, req.ExecID, req.Timeout()+execMargin, func(ctx context.Context, _ string) (any, error) {
		result, err := agent.Exec(ctx, req)
		if err != nil {
			return nil, agentError(err)
		}
		return newExecResult(result), nil
	}), nil
}

// execPollInterval is how often followExec looks.
const execPollInterval = 500 * time.Millisecond

// takeOver asks which exec, if any, an earlier Manager left running. The
// sandbox is not reachable if there is no answer for takeoverTimeout. If the
// answer is a failure, the sandbox is there and taken to be idle: the agent
// itself refuses whatever would collide.
func (s *session) takeOver(ctx context.Context, ref *SandboxRef) (execID string, reachable bool, err error) {
	deadline := time.Now().Add(s.m.takeoverTimeout)
	for {
		status, err := s.agentStatus(ctx, ref)
		if err == nil {
			if !agentapi.ValidID(status.RunningExecID) {
				return "", true, nil
			}
			return status.RunningExecID, true, nil
		}
		if _, answered := errors.AsType[*agentapi.Error](err); answered {
			slog.Warn("sandbox taken over without its status", "session_key", s.key, "error", err)
			return "", true, nil
		}
		if time.Until(deadline) < takeoverInterval {
			slog.Error("sandbox does not answer and counts as lost", "session_key", s.key, "epoch", ref.Epoch, "error", err)
			return "", false, nil
		}
		select {
		case <-time.After(takeoverInterval):
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-s.m.running.Done():
			return "", false, s.m.fenced()
		}
	}
}

func (s *session) agentStatus(ctx context.Context, ref *SandboxRef) (*agentapi.Status, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	agent, err := s.agent(ref)
	if err != nil {
		return nil, err
	}
	return agent.Status(ctx)
}

// followExec makes an exec that is already running the current operation. It
// requires s.mu.
func (s *session) followExec(ctx context.Context, execID string) {
	sandbox := s.sandbox
	s.start(ctx, OpExec, execID, agentapi.MaxExecTimeout+execMargin, func(ctx context.Context, _ string) (any, error) {
		agent, err := s.agent(sandbox)
		if err != nil {
			return nil, err
		}
		ticker := time.NewTicker(execPollInterval)
		defer ticker.Stop()
		for {
			result, err := agent.GetExec(ctx, execID)
			if err != nil {
				return nil, agentError(err)
			}
			if result.Status != agentapi.ExecRunning {
				return newExecResult(result), nil
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	})
}

// GetExec returns an exec without waiting for it. The sandbox keeps the last
// 32 results, and they are gone with it.
func (m *Manager) GetExec(ctx context.Context, namespace, id, execID string) (*ExecResult, error) {
	if !agentapi.ValidID(execID) {
		return nil, fmt.Errorf("%w: exec ID", ErrInvalidArgument)
	}
	s, err := m.acquire(namespace, id)
	if err != nil {
		return nil, err
	}
	defer m.release(s)
	if err = s.lock(ctx); err != nil {
		return nil, err
	}
	err = s.ready()
	sandbox := s.sandbox
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	agent, err := s.agent(sandbox)
	if err != nil {
		return nil, err
	}
	result, err := agent.GetExec(ctx, execID)
	if failure, ok := errors.AsType[*agentapi.Error](err); ok && failure.Code == agentapi.CodeNotFound {
		return nil, ErrExecNotFound
	}
	if err != nil {
		return nil, agentError(err)
	}
	return newExecResult(result), nil
}
