package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrResponseTooLarge reports a response over MaxBodyBytes. The agent shares a
// VM with untrusted code, so its answers are not trusted to be reasonable.
var ErrResponseTooLarge = errors.New("agentapi: response too large")

// Client talks to the agent of one Pod. Failures reported by the agent are
// *Error; anything else means that the outcome is unknown.
type Client struct {
	http        http.Client
	baseURL     string
	credentials Credentials
}

// NewClient returns a Client using what hakoniwa.Runtime.AgentClient returned.
// Redirects are not followed, as they could carry the token elsewhere.
func NewClient(httpClient *http.Client, baseURL string, credentials Credentials) *Client {
	c := &Client{http: *httpClient, baseURL: strings.TrimSuffix(baseURL, "/"), credentials: credentials}
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// Health returns nil once the agent is up.
func (c *Client) Health(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/healthz", nil, nil)
}

// Status returns what the agent is doing.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	var status Status
	if err := c.call(ctx, http.MethodGet, "/status", nil, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// Exec runs a command and waits for its end. The command keeps running if ctx
// is canceled; repeat the request to get its result.
func (c *Client) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	var result ExecResult
	if err := c.call(ctx, http.MethodPost, "/exec", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetExec returns the current state of an exec without waiting.
func (c *Client) GetExec(ctx context.Context, execID string) (*ExecResult, error) {
	var result ExecResult
	if err := c.call(ctx, http.MethodGet, "/execs/"+url.PathEscape(execID), nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CancelExec kills an exec and returns its final state. It does nothing to one
// that has ended.
func (c *Client) CancelExec(ctx context.Context, execID string) (*ExecResult, error) {
	var result ExecResult
	if err := c.call(ctx, http.MethodPost, "/execs/"+url.PathEscape(execID)+"/cancel", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// PrepareCheckpoint archives what changed in the workspace. Repeating it with the
// same OpID returns the archive that is already there.
func (c *Client) PrepareCheckpoint(ctx context.Context, req PrepareRequest) (*PrepareResponse, error) {
	var resp PrepareResponse
	if err := c.call(ctx, http.MethodPost, "/checkpoints/prepare", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CommitUpload makes the agent upload a prepared archive. Repeating it after a
// success does nothing.
func (c *Client) CommitUpload(ctx context.Context, opID string, req UploadRequest) error {
	return c.call(ctx, http.MethodPost, "/checkpoints/"+url.PathEscape(opID)+"/commit-upload", req, nil)
}

// FinishCheckpoint discards a prepared archive, uploaded or not. It succeeds
// if there is none.
func (c *Client) FinishCheckpoint(ctx context.Context, opID string) error {
	return c.call(ctx, http.MethodPost, "/checkpoints/"+url.PathEscape(opID)+"/finish", nil, nil)
}

// Restore replaces the contents of the workspace. If it fails the workspace
// may be incomplete and the sandbox must not be used.
func (c *Client) Restore(ctx context.Context, req RestoreRequest) error {
	return c.call(ctx, http.MethodPost, "/restore", req, nil)
}

// PrepareSnapshot makes a janitor archive a directory.
func (c *Client) PrepareSnapshot(ctx context.Context, req SnapshotRequest) (*SnapshotResponse, error) {
	var resp SnapshotResponse
	if err := c.call(ctx, http.MethodPost, "/prepare", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// UploadSnapshot makes a janitor upload the archive it prepared.
func (c *Client) UploadSnapshot(ctx context.Context, req SnapshotUploadRequest) error {
	return c.call(ctx, http.MethodPost, "/upload", req, nil)
}

// ClearShared makes a janitor delete what is in a directory. It succeeds if there is none.
func (c *Client) ClearShared(ctx context.Context, dir SharedDir) error {
	return c.call(ctx, http.MethodPost, "/clear", dir, nil)
}

// DiscardSnapshot makes a janitor delete the archive it prepared, uploaded or
// not. It succeeds if there is none.
func (c *Client) DiscardSnapshot(ctx context.Context) error {
	return c.call(ctx, http.MethodPost, "/discard", nil, nil)
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader = http.NoBody
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("agentapi: encode request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("agentapi: %w", err)
	}
	c.credentials.Sign(req.Header)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("agentapi: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	content, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("agentapi: %s %s: read response: %w", method, path, err)
	}
	if len(content) > MaxBodyBytes {
		return fmt.Errorf("%s %s: %w", method, path, ErrResponseTooLarge)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		failure := Error{Status: resp.StatusCode}
		if json.Unmarshal(content, &failure) != nil || failure.Code == "" {
			return fmt.Errorf("agentapi: %s %s: unexpected status %d", method, path, resp.StatusCode)
		}
		return &failure
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(content, out); err != nil {
		return fmt.Errorf("agentapi: %s %s: decode response: %w", method, path, err)
	}
	return nil
}
