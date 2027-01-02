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
	"sync"
	"time"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
	"github.com/illumination-k/hakoniwa/workspace"
)

// Config configures an Agent. All fields are required except Env
// and ChunkBytes.
type Config struct {
	Credentials agentapi.Credentials
	// WorkspaceDir is what checkpoints contain.
	WorkspaceDir string
	// TmpDir is the TMPDIR of commands. It is not part of checkpoints.
	TmpDir string
	// ArchiveDir holds an archive until it is uploaded.
	ArchiveDir string
	// ChunkBytes is the size of the parts that archives are uploaded in, as the
	// storage limits that of objects. 0 is 512 MiB.
	ChunkBytes int64
	// Env is the base environment of commands.
	Env []string
	// StopProcesses ends all processes other than the agent and returns once
	// they are gone. It is StopAllProcesses unless the agent is not PID 1.
	StopProcesses func(context.Context) error
}

// Agent executes one operation at a time: a command, a checkpoint step or a
// restore.
type Agent struct {
	config    Config
	workspace *workspace.Workspace // also decides whose turn it is

	mu    sync.Mutex   // taken before calling workspace, if both are needed
	execs []*execution // the most recent ones, oldest first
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
	a := &Agent{config: config}
	var err error
	a.workspace, err = workspace.New(workspace.Config{
		Dir:        config.WorkspaceDir,
		StagingDir: config.ArchiveDir,
		Quiesce:    a.stopProcesses,
		Patterns:   archive.SecretsPatterns(),
		ChunkBytes: config.ChunkBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	// Otherwise checkpoints would contain temporary files and a restore delete them.
	if a.config.TmpDir, err = a.workspace.Outside(config.TmpDir); err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	return a, nil
}

func (a *Agent) status() agentapi.Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	status := agentapi.Status{Checkpointing: a.workspace.Staging()}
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

func removeFile(path string) {
	if err := os.Remove(path); err != nil {
		slog.Error("remove archive", "error", err)
	}
}
