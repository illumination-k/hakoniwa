//go:build linux

package agent_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa/internal/agent"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

const initHelper = "HK_TEST_INIT_HELPER"

// TestNotInitHelper only runs inside the namespace made by TestAsInit. If the
// check were broken, it would kill every process it can see.
func TestNotInitHelper(t *testing.T) {
	if os.Getenv(initHelper) == "" || os.Getpid() == 1 {
		t.Skip("only runs under TestAsInit")
	}
	if err := agent.StopAllProcesses(t.Context()); !errors.Is(err, agent.ErrNotInit) {
		t.Fatalf("error = %v, want ErrNotInit", err)
	}
}

// TestAsInit runs TestInitHelper as PID 1 of a new PID namespace, where the
// real StopAllProcesses can be exercised without harm.
func TestAsInit(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInitHelper$", "-test.v", "-test.timeout=30s") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), initHelper+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS, Pdeathsig: syscall.SIGKILL}
	if os.Geteuid() != 0 {
		cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWUSER
		cmd.SysProcAttr.UidMappings = []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}}
		cmd.SysProcAttr.GidMappings = []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}}
	}
	output, err := cmd.CombinedOutput()
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOSPC) {
		t.Skipf("cannot create a PID namespace: %v", err)
	}
	if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == cannotMount {
		t.Skipf("cannot mount /proc: %s", output)
	}
	if err != nil {
		t.Errorf("%v\n%s", err, output)
	}
}

const cannotMount = 77

func TestInitHelper(t *testing.T) {
	if os.Getenv(initHelper) == "" {
		t.Skip("only runs under TestAsInit")
	}
	if os.Getpid() != 1 {
		t.Fatal("not PID 1")
	}
	// Show this namespace in /proc, without affecting the host's mounts.
	if err := errors.Join(
		syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""),
		syscall.Mount("proc", "/proc", "proc", 0, ""),
	); err != nil {
		println(err.Error())
		os.Exit(cannotMount)
	}

	notInit := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNotInitHelper$", "-test.v") //nolint:gosec // this test binary
	if output, err := notInit.CombinedOutput(); err != nil || !strings.Contains(string(output), "--- PASS") {
		t.Errorf("outside PID 1: %v\n%s", err, output)
	}

	config := newSandbox(t).config
	config.StopProcesses = agent.StopAllProcesses
	a, err := agent.New(config)
	must(t, err)
	server := httptest.NewServer(a.Handler())
	defer server.Close()
	client := agentapi.NewClient(http.DefaultClient, server.URL, config.Credentials)

	for name, script := range map[string]string{
		"background":      "sleep 1000 & echo started",
		"daemon":          "setsid sh -c 'setsid sleep 1000 & sleep 1000' & echo started",
		"ignores signals": "sh -c 'trap \"\" TERM HUP INT; while :; do sleep 0.01; done' & echo started",
		"stopped":         "sleep 1000 & kill -STOP $!; echo started",
		"keeps forking":   "f() { f & }; f & echo started",
		"many":            "for i in $(seq 100); do setsid sleep 1000 & done; echo started",
	} {
		begin := time.Now()
		var result *agentapi.ExecResult
		result, err = client.Exec(t.Context(), shell("e"+strconv.FormatInt(begin.UnixNano(), 10), script))
		must(t, err)
		// The leftovers hold stdout, so this also shows that the agent does not
		// wait for them.
		if result.Status != agentapi.ExecCompleted || string(result.Stdout) != "started\n" || time.Since(begin) > 5*time.Second {
			t.Errorf("%s: %+v after %v", name, result, time.Since(begin))
		}
		if left := processes(t); len(left) != 0 {
			t.Errorf("%s: processes %v survive", name, left)
		}
	}

	timeout := shell("timeout", "setsid sleep 1000 & sleep 1000")
	timeout.TimeoutSeconds = 1
	timedOut, err := client.Exec(t.Context(), timeout)
	must(t, err)
	if left := processes(t); timedOut.Status != agentapi.ExecTimedOut || len(left) != 0 {
		t.Errorf("timeout: %+v, processes %v survive", timedOut, left)
	}
}

func processes(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	must(t, err)
	var pids []string
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err == nil && entry.Name() != "1" {
			pids = append(pids, entry.Name())
		}
	}
	return pids
}
