package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// execution is one command, running or finished.
type execution struct {
	id     string
	ctx    context.Context //nolint:containedctx // canceled to kill the command
	cancel context.CancelFunc
	// release gives the workspace back.
	release func()
	done    chan struct{} // closed once result is final

	// The rest is guarded by Agent.mu. result is replaced, never modified. The
	// captures are nil unless the command is running.
	result         agentapi.ExecResult
	stdout, stderr *capture
}

// state requires Agent.mu.
func (e *execution) state() *agentapi.ExecResult {
	result := e.result
	if e.stdout != nil {
		result.Stdout, result.StdoutTruncated = e.stdout.tail.result()
		result.Stderr, result.StderrTruncated = e.stderr.tail.result()
	}
	return &result
}

// exec runs a command, or joins the one that has the same ID. The command
// outlives ctx, which only limits the wait.
func (a *Agent) exec(ctx context.Context, req agentapi.ExecRequest) (*agentapi.ExecResult, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	e, err := a.startExec(ctx, req)
	if err != nil {
		return nil, err
	}
	return a.waitExec(ctx, e)
}

func (a *Agent) waitExec(ctx context.Context, e *execution) (*agentapi.ExecResult, error) {
	select {
	case <-e.done:
		return a.getExec(e), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// cancelExec kills a command, if it is still running, and waits for its end.
func (a *Agent) cancelExec(ctx context.Context, id string) (*agentapi.ExecResult, error) {
	a.mu.Lock()
	e := a.findExec(id)
	a.mu.Unlock()
	if e == nil {
		return nil, errNoExec
	}
	e.cancel()
	return a.waitExec(ctx, e)
}

func (a *Agent) startExec(ctx context.Context, req agentapi.ExecRequest) (*execution, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e := a.findExec(req.ExecID); e != nil {
		return e, nil
	}
	release, err := a.workspace.Use("exec " + req.ExecID)
	if err != nil {
		return nil, protocolError(err)
	}
	ctx = context.WithoutCancel(ctx)
	execCtx, cancel := context.WithCancel(ctx)
	e := &execution{
		id:      req.ExecID,
		ctx:     execCtx,
		cancel:  cancel,
		release: release,
		done:    make(chan struct{}),
		result:  agentapi.ExecResult{ExecID: req.ExecID, Status: agentapi.ExecRunning, StartedAt: time.Now().UTC()},
	}
	// Only the newest can be running, so this never drops a running one.
	a.execs = append(a.execs, e)
	if excess := len(a.execs) - agentapi.KeptExecs; excess > 0 {
		clear(a.execs[:excess])
		a.execs = a.execs[excess:]
	}
	go a.runExec(ctx, e, req, e.result)
	return e, nil
}

func (a *Agent) runExec(ctx context.Context, e *execution, req agentapi.ExecRequest, result agentapi.ExecResult) {
	defer e.cancel()
	// The previous exec already did this. Make sure, as it may have failed.
	err := a.stopProcesses(ctx)
	if err == nil {
		err = a.runCommand(ctx, e, req, &result)
	}
	if err != nil {
		result.Status = agentapi.ExecFailed
		result.Error = err.Error()
	}
	result.FinishedAt = new(time.Now().UTC())

	a.mu.Lock()
	defer a.mu.Unlock()
	e.result, e.stdout, e.stderr = result, nil, nil
	e.release()
	close(e.done)
}

// findExec requires a.mu.
func (a *Agent) findExec(id string) *execution {
	for _, e := range a.execs {
		if e.id == id {
			return e
		}
	}
	return nil
}

// getExec returns the current state of e.
func (a *Agent) getExec(e *execution) *agentapi.ExecResult {
	a.mu.Lock()
	defer a.mu.Unlock()
	return e.state()
}

var errNoExec = &agentapi.Error{Status: http.StatusNotFound, Code: agentapi.CodeNotFound, Message: "no such exec"}

func (a *Agent) getExecByID(id string) (*agentapi.ExecResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.findExec(id)
	if e == nil {
		return nil, errNoExec
	}
	return e.state(), nil
}

// runCommand runs the command until it ends or e is canceled, which ctx is not,
// stops whatever it left behind and fills in result. An error means that the command was not started.
func (a *Agent) runCommand(ctx context.Context, e *execution, req agentapi.ExecRequest, result *agentapi.ExecResult) error {
	commandCtx, cancel := context.WithTimeout(e.ctx, req.Timeout())
	defer cancel()

	cmd := exec.CommandContext(commandCtx, req.Command[0], req.Command[1:]...) //nolint:gosec // running commands is the purpose
	cmd.Dir = req.Cwd
	if !filepath.IsAbs(cmd.Dir) {
		cmd.Dir = filepath.Join(a.workspace.Dir(), cmd.Dir)
	}
	cmd.Env = append(cmd.Env, a.config.Env...)
	cmd.Env = append(cmd.Env, "TMPDIR="+a.config.TmpDir)
	for name, value := range req.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	killed := false
	cmd.Cancel = func() error {
		// Whether the command itself was still there decides the outcome, so it
		// goes first: killing the group could let Wait collect it before.
		if err := cmd.Process.Kill(); err != nil {
			return err
		}
		killed = true
		// stopProcesses gets the rest; killing the group here makes timeouts
		// work for ordinary children when the agent is not PID 1.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return nil
	}

	stdout, err := newCapture()
	if err != nil {
		return err
	}
	defer stdout.close()
	stderr, err := newCapture()
	if err != nil {
		return err
	}
	defer stderr.close()
	// These are files, so Wait does not wait for background processes that
	// still hold them.
	cmd.Stdout, cmd.Stderr = stdout.writer, stderr.writer
	if err := start(cmd, req.Stdin); err != nil {
		if e.ctx.Err() != nil {
			result.Status = agentapi.ExecCanceled
			return nil
		}
		return err
	}
	stdout.start()
	stderr.start()
	a.mu.Lock()
	e.stdout, e.stderr = stdout, stderr
	a.mu.Unlock()

	waitErr := cmd.Wait()
	if err := a.stopProcesses(ctx); err != nil {
		// The result stands. The next operation tries again before it starts.
		slog.Error("after exec", "exec_id", req.ExecID, "error", err)
	}
	result.Stdout, result.StdoutTruncated = stdout.finish()
	result.Stderr, result.StderrTruncated = stderr.finish()
	if killed {
		result.Status = agentapi.ExecTimedOut
		if errors.Is(commandCtx.Err(), context.Canceled) {
			result.Status = agentapi.ExecCanceled
		}
		return nil
	}
	if _, ok := errors.AsType[*exec.ExitError](waitErr); waitErr != nil && !ok {
		slog.Error("wait for command", "exec_id", req.ExecID, "error", waitErr)
	}
	result.Status = agentapi.ExecCompleted
	result.ExitCode = new(exitCode(cmd.ProcessState))
	return nil
}

// start starts cmd and feeds it stdin in the background.
func start(cmd *exec.Cmd, stdin []byte) error {
	if len(stdin) == 0 {
		return cmd.Start()
	}
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		// Commands need not read their input. Wait closes the pipe, which ends
		// this write in any case.
		_, _ = pipe.Write(stdin)
		_ = pipe.Close()
	}()
	return nil
}

func exitCode(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return state.ExitCode()
}

// capture collects the end of one output stream.
type capture struct {
	reader, writer *os.File
	tail           tail
	done           chan struct{}
}

func newCapture() (*capture, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create pipe: %w", err)
	}
	return &capture{reader: reader, writer: writer, tail: tail{max: agentapi.MaxOutputBytes}, done: make(chan struct{})}, nil
}

// start begins reading. The command has its own copy of the write end, so drop
// ours to see the end of the stream.
func (c *capture) start() {
	_ = c.writer.Close()
	go func() {
		defer close(c.done)
		_, _ = io.Copy(&c.tail, c.reader)
	}()
}

// drainTimeout bounds the wait for processes that survived stopProcesses and
// still hold the stream. Normally there are none.
const drainTimeout = time.Second

// finish returns the output once the stream has ended.
func (c *capture) finish() (output []byte, truncated bool) {
	_ = c.reader.SetReadDeadline(time.Now().Add(drainTimeout))
	<-c.done
	return c.tail.result()
}

func (c *capture) close() {
	_ = c.writer.Close()
	_ = c.reader.Close()
}
