package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"
)

// sandboxes is a client of "hakoniwa serve".
type sandboxes struct {
	url, key string
}

type operation struct {
	Type   string `json:"type"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

type sandbox struct {
	ID        string     `json:"id"`
	State     string     `json:"state"`
	HeadGen   int64      `json:"head_gen"`
	CurrentOp *operation `json:"current_op"`
	LastOp    *operation `json:"last_op"`
}

type execResult struct {
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
	Error    string `json:"error"`
	Stdout   []byte `json:"stdout"`
	Stderr   []byte `json:"stderr"`
}

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

const pollInterval = 500 * time.Millisecond

func sleep(ctx context.Context) error {
	select {
	case <-time.After(pollInterval):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *sandboxes) call(ctx context.Context, method, path string, in, out any) (status int, err error) {
	var body io.Reader
	if in != nil {
		data, marshalErr := json.Marshal(in)
		if marshalErr != nil {
			return 0, marshalErr
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= http.StatusBadRequest {
		var failure struct {
			Error apiError `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&failure); err != nil {
			return resp.StatusCode, fmt.Errorf("%s %s: %s", method, path, resp.Status)
		}
		return resp.StatusCode, &failure.Error
	}
	if resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
}

func sessionPath(id string) string { return "/v1/sessions/" + url.PathEscape(id) }

func (c *sandboxes) list(ctx context.Context) ([]sandbox, error) {
	var out struct {
		Sessions []sandbox `json:"sessions"`
	}
	_, err := c.call(ctx, http.MethodGet, "/v1/sessions", nil, &out)
	return out.Sessions, err
}

// settle waits for an operation that outlived its request.
func (c *sandboxes) settle(ctx context.Context, id string) (*sandbox, error) {
	for {
		var s sandbox
		if _, err := c.call(ctx, http.MethodGet, sessionPath(id), nil, &s); err != nil {
			return nil, err
		}
		if s.CurrentOp == nil {
			if s.LastOp != nil && s.LastOp.Error != "" {
				return nil, fmt.Errorf("%s: %s", s.LastOp.Type, s.LastOp.Error)
			}
			return &s, nil
		}
		if err := sleep(ctx); err != nil {
			return nil, err
		}
	}
}

func (c *sandboxes) ensure(ctx context.Context, id string) error {
	// The workspace belongs to root, which git distrusts.
	env := map[string]string{
		"GIT_CONFIG_COUNT": "4",
		"GIT_CONFIG_KEY_0": "safe.directory", "GIT_CONFIG_VALUE_0": "*",
		"GIT_CONFIG_KEY_1": "user.name", "GIT_CONFIG_VALUE_1": "demo",
		"GIT_CONFIG_KEY_2": "user.email", "GIT_CONFIG_VALUE_2": "demo@example.invalid",
		"GIT_CONFIG_KEY_3": "init.defaultBranch", "GIT_CONFIG_VALUE_3": "main",
	}
	status, err := c.call(ctx, http.MethodPut, sessionPath(id), map[string]any{"env": env}, &sandbox{})
	if err == nil && status == http.StatusAccepted {
		_, err = c.settle(ctx, id)
	}
	return err
}

// exec runs a script and reports its output while it runs. If ctx is canceled,
// so is the script.
func (c *sandboxes) exec(ctx context.Context, id, script string, progress func(*execResult)) (*execResult, error) {
	execID := "demo-" + rand.Text()
	path := sessionPath(id) + "/execs/" + execID
	defer context.AfterFunc(ctx, func() {
		cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if _, err := c.call(cancelCtx, http.MethodPost, path+"/cancel", map[string]any{}, &execResult{}); err != nil {
			log.Printf("cancel: %v", err)
		}
	})()
	var result execResult
	_, err := c.call(ctx, http.MethodPost, sessionPath(id)+"/exec", map[string]any{
		"exec_id": execID, "command": []string{"bash", "-c", script}, "wait_seconds": 1,
	}, &result)
	for err == nil && result.Status == "running" {
		if err = sleep(ctx); err == nil {
			result = execResult{}
			_, err = c.call(ctx, http.MethodGet, path, nil, &result)
			progress(&result)
		}
	}
	return &result, err
}

// destroy also succeeds if there is no such session, and waits for what it is
// still doing.
func (c *sandboxes) destroy(ctx context.Context, id string) error {
	for {
		_, err := c.call(ctx, http.MethodDelete, sessionPath(id)+"?retain_seconds=0", nil, &sandbox{})
		var failure *apiError
		switch {
		case errors.As(err, &failure) && failure.Code == "session_not_found":
			return nil
		case failure == nil || !failure.Retryable:
			return err
		}
		if err := sleep(ctx); err != nil {
			return err
		}
	}
}

// checkpoint returns the generation that now holds the workspace.
func (c *sandboxes) checkpoint(ctx context.Context, id string) (int64, error) {
	var result struct {
		Gen int64 `json:"gen"`
	}
	status, err := c.call(ctx, http.MethodPost, sessionPath(id)+"/checkpoints", map[string]any{}, &result)
	if err != nil || status != http.StatusAccepted {
		return result.Gen, err
	}
	s, err := c.settle(ctx, id)
	if err != nil {
		return 0, err
	}
	return s.HeadGen, nil
}

func (c *sandboxes) restore(ctx context.Context, id string, gen int64) error {
	status, err := c.call(ctx, http.MethodPost, sessionPath(id)+"/restore", map[string]any{"gen": gen}, &sandbox{})
	if err == nil && status == http.StatusAccepted {
		_, err = c.settle(ctx, id)
	}
	return err
}
