//go:build linux

// Command hk-agent runs inside a sandbox as PID 1 of the workload container.
// It executes commands and checkpoints the workspace for the coordinator. See
// package agentapi for the protocol and the environment variables.
//
// "hk-agent janitor" cleans up the shared volume instead, in a Pod of its own that
// runs nothing else.
//
// "hk-agent install <path>" copies the program itself to path. This is how an
// init container brings it into a sandbox whose image does not have it.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/illumination-k/hakoniwa/internal/agent"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

func main() {
	f := run
	switch {
	case len(os.Args) == 3 && os.Args[1] == "install":
		f = func() error { return install(os.Args[2]) }
	case len(os.Args) == 2 && os.Args[1] == "janitor":
		f = runJanitor
	}
	if err := f(); err != nil {
		slog.Error("hk-agent", "error", err)
		os.Exit(1)
	}
}

func run() error {
	if os.Getpid() != 1 {
		return agent.ErrNotInit
	}
	// Commands run as the same user. This keeps them from reading the token in
	// /proc/1/environ or attaching a debugger to the agent.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl: %w", err)
	}
	config, err := configFromEnv(os.Environ())
	if err != nil {
		return err
	}
	a, err := agent.New(config)
	if err != nil {
		return err
	}
	return serve(a.Handler())
}

func runJanitor() error {
	epoch, err := strconv.ParseInt(os.Getenv(agentapi.EnvEpoch), 10, 64)
	if err != nil {
		return fmt.Errorf("%s: %w", agentapi.EnvEpoch, err)
	}
	j, err := agent.NewJanitor(agent.JanitorConfig{
		Credentials: agentapi.Credentials{
			Token:      os.Getenv(agentapi.EnvPodToken),
			SessionKey: os.Getenv(agentapi.EnvSessionKey),
			Epoch:      epoch,
		},
		SessionsDir: os.Getenv(agentapi.EnvSessionsDir),
		ArchiveDir:  os.Getenv(agentapi.EnvArchiveDir),
	})
	if err != nil {
		return err
	}
	return serve(j.Handler())
}

// serve returns once the process is asked to end.
func serve(handler http.Handler) error {
	addr := os.Getenv(agentapi.EnvListenAddr)
	if addr == "" {
		addr = agentapi.DefaultListenAddr
	}
	// PID 1 ignores SIGTERM unless it handles it, which would delay the
	// deletion of every Pod by the whole grace period.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	server := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	context.AfterFunc(ctx, func() { _ = server.Close() })
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func install(path string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	source, err := os.Open(self) //nolint:gosec // its own path
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	target, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o500) //nolint:gosec // given by the Pod
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	// The umask may have removed permissions.
	return errors.Join(err, target.Chmod(0o555), target.Close())
}

func configFromEnv(environ []string) (agent.Config, error) {
	own := map[string]string{}
	var rest []string
	for _, entry := range environ {
		if name, value, _ := strings.Cut(entry, "="); strings.HasPrefix(name, agentapi.EnvPrefix) {
			own[name] = value
		} else {
			rest = append(rest, entry)
		}
	}
	epoch, err := strconv.ParseInt(own[agentapi.EnvEpoch], 10, 64)
	if err != nil {
		return agent.Config{}, fmt.Errorf("%s: %w", agentapi.EnvEpoch, err)
	}
	return agent.Config{
		Credentials: agentapi.Credentials{
			Token:      own[agentapi.EnvPodToken],
			SessionKey: own[agentapi.EnvSessionKey],
			Epoch:      epoch,
		},
		WorkspaceDir:  own[agentapi.EnvWorkspaceDir],
		TmpDir:        own[agentapi.EnvTmpDir],
		ArchiveDir:    own[agentapi.EnvArchiveDir],
		Env:           rest,
		StopProcesses: agent.StopAllProcesses,
	}, nil
}
