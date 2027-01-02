// Package agent is the program inside a sandbox that runs commands and moves
// the workspace to and from object storage on behalf of the coordinator. It is
// meant to be PID 1 of the workload container: only that makes it possible to
// stop every process a command left behind, which is what makes the workspace
// quiescent between commands.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// Config configures an Agent. All fields are required except Env.
type Config struct {
	Credentials agentapi.Credentials
	// WorkspaceDir is what checkpoints contain.
	WorkspaceDir string
	// WorkspaceReused tells that WorkspaceDir may have files of an earlier
	// sandbox. They are removed before anything uses the workspace.
	WorkspaceReused bool
	// TmpDir is the TMPDIR of commands. It is not part of checkpoints.
	TmpDir string
	// ArchiveDir holds an archive while it is transferred.
	ArchiveDir string
	// Env is the base environment of commands.
	Env []string
	// StopProcesses ends all processes other than the agent and returns once
	// they are gone. It is StopAllProcesses unless the agent is not PID 1.
	StopProcesses func(context.Context) error
}

// Agent executes one operation at a time: a command, a checkpoint step or a
// restore.
type Agent struct {
	config  Config
	storage *http.Client

	mu sync.Mutex
	// current describes the operation in progress; it is empty when idle.
	current string
	// preparing is set while staged is being made.
	preparing bool
	execs     []*execution // the most recent ones, oldest first
	staged    *stagedArchive
	// stale is set while the workspace may have files of an earlier sandbox.
	// Only the operation in progress may use it.
	stale bool
}

// stagedArchive is a prepared checkpoint.
type stagedArchive struct {
	opID     string
	file     *archive.File
	uploaded bool
}

// New checks config and returns an idle Agent.
func New(config Config) (*Agent, error) {
	c := config.Credentials
	if c.Token == "" || c.SessionKey == "" || c.Epoch < 1 {
		return nil, errors.New("agent: credentials are incomplete")
	}
	if config.StopProcesses == nil {
		return nil, errors.New("agent: StopProcesses is not set")
	}
	for _, dir := range []*string{&config.WorkspaceDir, &config.TmpDir, &config.ArchiveDir} {
		if !filepath.IsAbs(*dir) {
			return nil, fmt.Errorf("agent: directory %q is not an absolute path", *dir)
		}
		resolved, err := filepath.EvalSymlinks(*dir)
		if err != nil {
			return nil, fmt.Errorf("agent: %w", err)
		}
		*dir = resolved
	}
	// Otherwise archives would contain themselves and a restore delete them.
	for _, dir := range []string{config.TmpDir, config.ArchiveDir} {
		if contains(config.WorkspaceDir, dir) || contains(dir, config.WorkspaceDir) {
			return nil, fmt.Errorf("agent: %s and the workspace %s overlap", dir, config.WorkspaceDir)
		}
	}
	return &Agent{config: config, storage: newStorageClient(), stale: config.WorkspaceReused}, nil
}

func contains(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// claim reserves the agent for an operation. The caller must hold a.mu and
// call a.end when done.
func (a *Agent) claim(operation string) error {
	if a.current != "" {
		return &agentapi.Error{Status: http.StatusConflict, Code: agentapi.CodeBusy, Message: a.current + " is in progress"}
	}
	a.current = operation
	return nil
}

// begin is claim for a new operation. It drops the archive staged by an
// earlier checkpoint: the coordinator runs one operation at a time, so
// starting another one means that it gave up on that checkpoint, for example
// because it restarted. Refusing instead would block the sandbox for good.
func (a *Agent) begin(operation string) error {
	if err := a.claim(operation); err != nil {
		return err
	}
	a.dropStaged()
	return nil
}

func (a *Agent) end() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.current = ""
	a.preparing = false
}

// dropStaged requires a.mu.
func (a *Agent) dropStaged() {
	if a.staged != nil {
		removeFile(a.staged.file.Path)
		a.staged = nil
	}
}

func (a *Agent) status() agentapi.Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	status := agentapi.Status{Checkpointing: a.preparing || a.staged != nil}
	// Only the newest can be running.
	if n := len(a.execs); n > 0 && a.execs[n-1].result.Status == agentapi.ExecRunning {
		status.RunningExecID = a.execs[n-1].id
	}
	return status
}

const stopTimeout = 10 * time.Second

func (a *Agent) stopProcesses(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()
	if err := a.config.StopProcesses(ctx); err != nil {
		return &agentapi.Error{
			Status:  http.StatusInternalServerError,
			Code:    agentapi.CodeNotQuiescent,
			Message: "stop leftover processes: " + err.Error(),
		}
	}
	return nil
}

// discardStale empties a reused workspace before its first use. It is not done
// when the agent starts: the sandbox that this one is to replace may be on the
// same directory, and goes on with it if this one never gets to do anything.
func (a *Agent) discardStale() error {
	if !a.stale {
		return nil
	}
	if err := clearDir(a.config.WorkspaceDir); err != nil {
		return fmt.Errorf("remove the files of an earlier sandbox: %w", err)
	}
	a.stale = false
	return nil
}

func removeFile(path string) {
	if err := os.Remove(path); err != nil {
		slog.Error("remove archive", "error", err)
	}
}
