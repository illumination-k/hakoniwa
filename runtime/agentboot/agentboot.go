// Package agentboot is what a hakoniwa.Runtime needs to start hk-agent in a
// sandbox and to tell when it is up. The protocol of the agent is internal.
package agentboot

import (
	"context"
	"strconv"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// Layout is where the agent finds things inside the sandbox. The directories
// must be absolute, exist and be writable by the agent. WorkspaceDir must
// neither contain another one nor be inside it.
type Layout struct {
	// Port is where the agent listens, on all addresses.
	Port int
	// WorkspaceDir is what checkpoints save.
	WorkspaceDir string
	TmpDir       string
	// ArchiveDir holds archives on their way from and to object storage.
	ArchiveDir string
}

// Variable is an environment variable.
type Variable struct{ Name, Value string }

// Environment returns the variables that configure the agent. They must win
// over those in spec.Env, which are for the commands that the agent runs.
func Environment(spec hakoniwa.SandboxSpec, layout Layout) []Variable {
	return []Variable{
		{agentapi.EnvListenAddr, ":" + strconv.Itoa(layout.Port)},
		{agentapi.EnvPodToken, spec.Token},
		{agentapi.EnvSessionKey, spec.SessionKey},
		{agentapi.EnvEpoch, strconv.FormatInt(spec.Epoch, 10)},
		{agentapi.EnvWorkspaceDir, layout.WorkspaceDir},
		{agentapi.EnvTmpDir, layout.TmpDir},
		{agentapi.EnvArchiveDir, layout.ArchiveDir},
	}
}

// Probe returns nil if the agent of this very sandbox answers and accepts the
// token, which is SandboxSpec.Token. CreateSandbox must not return before.
func Probe(ctx context.Context, runtime hakoniwa.Runtime, ref *hakoniwa.SandboxRef, token string) error {
	client, baseURL, err := runtime.AgentClient(ref)
	if err != nil {
		return err
	}
	credentials := agentapi.Credentials{Token: token, SessionKey: ref.SessionKey, Epoch: ref.Epoch}
	_, err = agentapi.NewClient(client, baseURL, credentials).Status(ctx)
	return err
}
