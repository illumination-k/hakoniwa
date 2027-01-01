package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"time"
)

// ErrNotInit reports that StopAllProcesses was called by a process other than
// PID 1. There it would kill processes that have nothing to do with a sandbox.
var ErrNotInit = errors.New("agent: not running as PID 1")

// StopAllProcesses kills every other process in the PID namespace and returns
// once none is left. Orphans are adopted by PID 1, so reaping them here is what
// makes them disappear. It must not run while an os/exec command is being
// waited for, as it would take its exit status.
func StopAllProcesses(ctx context.Context) error {
	if os.Getpid() != 1 {
		return ErrNotInit
	}
	for {
		// This gets all of them at once, including those that are just being
		// forked, which going through the list could miss forever.
		if err := syscall.Kill(-1, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("kill all processes: %w", err)
		}
		reap()
		pids, err := otherProcesses()
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			return nil
		}
		// Most of these are about to exit. Unlike the call above, this tells if one
		// cannot be killed.
		for _, pid := range pids {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return fmt.Errorf("kill process %d: %w", pid, err)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d processes survive: %w", len(pids), ctx.Err())
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// reap collects all children that have exited.
func reap() {
	for {
		pid, err := syscall.Wait4(-1, nil, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
	}
}

func otherProcesses() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid != 1 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}
