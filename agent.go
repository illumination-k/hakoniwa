package hakoniwa

import (
	"context"
	"errors"
	"fmt"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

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

func (s *session) agentStatus(ctx context.Context, ref *SandboxRef) (*agentapi.Status, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	agent, err := s.agent(ref)
	if err != nil {
		return nil, err
	}
	return agent.Status(ctx)
}
