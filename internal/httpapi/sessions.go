package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"
	"uuid"

	"github.com/illumination-k/hakoniwa"
)

// session is how a session is represented everywhere. Epochs, Pod names and
// addresses are internal and left out.
type session struct {
	// Outcome is only set in the response to ensure.
	Outcome             hakoniwa.EnsureOutcome `json:"outcome,omitempty"`
	ID                  string                 `json:"id"`
	Incarnation         string                 `json:"incarnation,omitempty"`
	SharedSubPath       string                 `json:"shared_subpath,omitempty"`
	State               hakoniwa.State         `json:"state,omitempty"`
	Reason              *string                `json:"reason"`
	Clean               *bool                  `json:"clean"`
	HeadGen             int64                  `json:"head_gen"`
	Template            string                 `json:"template,omitempty"`
	Env                 map[string]string      `json:"env"`
	Labels              map[string]string      `json:"labels"`
	IdleTimeoutSeconds  int64                  `json:"idle_timeout_seconds"`
	CurrentOp           *operation             `json:"current_op"`
	LastOp              *operation             `json:"last_op"`
	LastCheckpointError *string                `json:"last_checkpoint_error"`
	CreatedAt           time.Time              `json:"created_at,omitzero"`
	IdleDeadline        *time.Time             `json:"idle_deadline"`
	PodDeadline         *time.Time             `json:"pod_deadline"`
	RetainUntil         *time.Time             `json:"retain_until"`
}

type operation struct {
	OpID   string                   `json:"op_id"`
	Type   hakoniwa.OperationType   `json:"type"`
	Status hakoniwa.OperationStatus `json:"status"`
	Error  string                   `json:"error,omitempty"`
}

func newSession(s *hakoniwa.Session) *session {
	return &session{
		ID:                  s.ID,
		Incarnation:         s.Incarnation,
		SharedSubPath:       s.SharedSubPath,
		State:               s.State,
		Reason:              optional(s.Reason),
		Clean:               s.Clean,
		HeadGen:             s.HeadGen,
		Template:            s.Spec.Template,
		Env:                 orEmpty(s.Spec.Env),
		Labels:              orEmpty(s.Labels),
		IdleTimeoutSeconds:  s.IdleTimeoutSeconds,
		CurrentOp:           newOperation(s.CurrentOp),
		LastOp:              newOperation(s.LastOp),
		LastCheckpointError: optional(failureText(s.LastCheckpointErr)),
		CreatedAt:           s.CreatedAt,
		IdleDeadline:        s.IdleDeadline,
		PodDeadline:         s.SandboxDeadline,
		RetainUntil:         s.RetainUntil,
	}
}

func newOperation(o *hakoniwa.Operation) *operation {
	if o == nil {
		return nil
	}
	return &operation{OpID: o.ID, Type: o.Type, Status: o.Status, Error: failureText(o.Err)}
}

// orEmpty makes clients see {} instead of null.
func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func ensure(c *call) (*response, error) {
	var req struct {
		Template           string            `json:"template"`
		Env                map[string]string `json:"env"`
		Labels             map[string]string `json:"labels"`
		IdleTimeoutSeconds int64             `json:"idle_timeout_seconds"`
		OnDestroyed        string            `json:"on_destroyed"`
		WaitSeconds        *int64            `json:"wait_seconds"`
	}
	if err := c.decode(&req); err != nil {
		return nil, err
	}
	if !slices.Contains([]string{"", "reject", "reattach"}, req.OnDestroyed) {
		return nil, invalid(`on_destroyed is neither "reject" nor "reattach"`)
	}
	resp, err := c.waited(req.WaitSeconds, func(ctx context.Context) (*response, error) {
		result, err := c.Ensure(ctx, c.namespace, c.id, hakoniwa.EnsureRequest{
			Spec:               hakoniwa.SessionSpec{Template: req.Template, Env: req.Env},
			Labels:             req.Labels,
			IdleTimeoutSeconds: req.IdleTimeoutSeconds,
			Reattach:           req.OnDestroyed == "reattach",
		})
		if err != nil {
			return nil, err
		}
		body := newSession(result.Session)
		body.Outcome = result.Outcome
		return ok(body), nil
	})
	return c.orPending(resp, err)
}

// orPending replaces the missing response of an operation that is not done.
func (c *call) orPending(resp *response, err error) (*response, error) {
	if resp == nil && err == nil {
		return c.pending(), nil
	}
	return resp, err
}

func get(c *call) (*response, error) {
	s, err := c.Get(c.request.Context(), c.namespace, c.id)
	if err != nil {
		return nil, err
	}
	return ok(newSession(s)), nil
}

func list(c *call) (*response, error) {
	phase := hakoniwa.State(c.request.URL.Query().Get("phase"))
	if !slices.Contains([]hakoniwa.State{
		"", hakoniwa.StateProvisioning, hakoniwa.StateReady, hakoniwa.StateSuspended, hakoniwa.StateDestroyed, hakoniwa.StatePurging,
	}, phase) {
		return nil, invalid("phase is unknown")
	}
	sessions, err := c.List(c.request.Context(), c.namespace, phase)
	if err != nil {
		return nil, err
	}
	body := make([]*session, 0, len(sessions))
	for _, s := range sessions {
		body = append(body, newSession(s))
	}
	return ok(map[string]any{"sessions": body}), nil
}

func destroy(c *call) (*response, error) {
	retain, err := c.queryInt("retain_seconds")
	if err != nil {
		return nil, err
	}
	wait, err := c.queryInt("wait_seconds")
	if err != nil {
		return nil, err
	}
	retention := hakoniwa.MaxRetention
	if retain != nil {
		if *retain < 0 || *retain > int64(hakoniwa.MaxRetention/time.Second) {
			return nil, invalid("retain_seconds is not between 0 and 604800")
		}
		retention = time.Duration(*retain) * time.Second
	}
	return c.orPending(c.waited(wait, func(ctx context.Context) (*response, error) {
		if err := c.Destroy(ctx, c.namespace, c.id, retention); err != nil {
			return nil, err
		}
		return &response{status: http.StatusNoContent}, nil
	}))
}

// queryInt returns nil if the parameter is missing.
func (c *call) queryInt(name string) (*int64, error) {
	query := c.request.URL.Query()
	if !query.Has(name) {
		return nil, nil
	}
	n, err := strconv.ParseInt(query.Get(name), 10, 64)
	if err != nil {
		return nil, invalid(name + " is not a number")
	}
	return &n, nil
}

// execResult is base64 where commands produce arbitrary bytes.
type execResult struct {
	ExecID          string              `json:"exec_id"`
	Status          hakoniwa.ExecStatus `json:"status"`
	ExitCode        *int                `json:"exit_code"`
	Error           string              `json:"error,omitempty"`
	Stdout          []byte              `json:"stdout"`
	Stderr          []byte              `json:"stderr"`
	StdoutTruncated bool                `json:"stdout_truncated"`
	StderrTruncated bool                `json:"stderr_truncated"`
	StartedAt       time.Time           `json:"started_at,omitzero"`
	FinishedAt      *time.Time          `json:"finished_at"`
}

func exec(c *call) (*response, error) {
	var req struct {
		ExecID         string            `json:"exec_id"`
		Command        []string          `json:"command"`
		Cwd            string            `json:"cwd"`
		Env            map[string]string `json:"env"`
		Stdin          []byte            `json:"stdin"`
		TimeoutSeconds int64             `json:"timeout_seconds"`
		WaitSeconds    *int64            `json:"wait_seconds"`
	}
	if err := c.decode(&req); err != nil {
		return nil, err
	}
	// Chosen here so that the client learns it even if it has to come back.
	req.ExecID = cmp.Or(req.ExecID, "exec_"+uuid.NewV7().String())
	resp, err := c.waited(req.WaitSeconds, func(ctx context.Context) (*response, error) {
		result, err := c.Exec(ctx, c.namespace, c.id, hakoniwa.ExecRequest{
			ExecID:         req.ExecID,
			Command:        req.Command,
			Cwd:            req.Cwd,
			Env:            req.Env,
			Stdin:          req.Stdin,
			TimeoutSeconds: req.TimeoutSeconds,
		})
		if err != nil {
			return nil, err
		}
		return ok(execResult(*result)), nil
	})
	if resp == nil && err == nil {
		return &response{http.StatusAccepted, execResult{ExecID: req.ExecID, Status: hakoniwa.ExecRunning}}, nil
	}
	return resp, err
}

func getExec(c *call) (*response, error) {
	result, err := c.GetExec(c.request.Context(), c.namespace, c.id, c.request.PathValue("exec_id"))
	if err != nil {
		return nil, err
	}
	return ok(execResult(*result)), nil
}

func cancelExec(c *call) (*response, error) {
	var req struct {
		WaitSeconds *int64 `json:"wait_seconds"`
	}
	if err := c.decode(&req); err != nil {
		return nil, err
	}
	return c.orPending(c.waited(req.WaitSeconds, func(ctx context.Context) (*response, error) {
		result, err := c.CancelExec(ctx, c.namespace, c.id, c.request.PathValue("exec_id"))
		if err != nil {
			return nil, err
		}
		return ok(execResult(*result)), nil
	}))
}

type checkpointResult struct {
	Gen       int64   `json:"gen"`
	Unchanged bool    `json:"unchanged"`
	Evicted   []int64 `json:"evicted"`
}

func newCheckpointResult(r *hakoniwa.CheckpointResult) *checkpointResult {
	return &checkpointResult{Gen: r.Gen, Unchanged: r.Unchanged, Evicted: append([]int64{}, r.Evicted...)}
}

func checkpoint(c *call) (*response, error) {
	var req struct {
		Label       string `json:"label"`
		WaitSeconds *int64 `json:"wait_seconds"`
	}
	if err := c.decode(&req); err != nil {
		return nil, err
	}
	return c.orPending(c.waited(req.WaitSeconds, func(ctx context.Context) (*response, error) {
		result, err := c.Checkpoint(ctx, c.namespace, c.id, hakoniwa.CheckpointRequest{Label: req.Label})
		if err != nil {
			return nil, err
		}
		return ok(newCheckpointResult(result)), nil
	}))
}

type generation struct {
	Gen       int64                   `json:"gen"`
	ParentGen int64                   `json:"parent_gen"`
	Kind      hakoniwa.GenerationKind `json:"kind"`
	Label     *string                 `json:"label"`
	// Bytes is the size of this generation alone, with all that it shares with
	// others. The sum over generations is not what is stored, which has shared data
	// once.
	Bytes     int64     `json:"bytes"`
	FileCount int64     `json:"file_count"`
	CreatedAt time.Time `json:"created_at"`
}

func generations(c *call) (*response, error) {
	manifests, err := c.ListGenerations(c.request.Context(), c.namespace, c.id)
	if err != nil {
		return nil, err
	}
	body := make([]generation, 0, len(manifests))
	for i := range manifests {
		m := &manifests[i]
		body = append(body, generation{
			Gen:       m.Gen,
			ParentGen: m.ParentGen,
			Kind:      m.Kind,
			Label:     m.Label,
			Bytes:     m.Bytes(),
			FileCount: m.Content.FileCount,
			CreatedAt: m.CreatedAt,
		})
	}
	return ok(map[string]any{"generations": body}), nil
}

// genSelector is a generation number or "head".
type genSelector int64

func (g *genSelector) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte(`"head"`)) {
		*g = genSelector(hakoniwa.HeadGeneration)
		return nil
	}
	var n uint64
	if err := json.Unmarshal(data, &n); err != nil || n > math.MaxInt64 || bytes.Equal(data, []byte("null")) {
		return invalid(`gen is neither a generation number nor "head"`)
	}
	*g = genSelector(n)
	return nil
}

func restore(c *call) (*response, error) {
	var req struct {
		Gen         *genSelector `json:"gen"`
		KeepCurrent *bool        `json:"keep_current"`
		WaitSeconds *int64       `json:"wait_seconds"`
	}
	if err := c.decode(&req); err != nil {
		return nil, err
	}
	if req.Gen == nil {
		return nil, invalid("gen is missing")
	}
	return c.orPending(c.waited(req.WaitSeconds, func(ctx context.Context) (*response, error) {
		result, err := c.Restore(ctx, c.namespace, c.id, hakoniwa.RestoreRequest{
			Gen:            int64(*req.Gen),
			DiscardCurrent: req.KeepCurrent != nil && !*req.KeepCurrent,
		})
		if err != nil {
			return nil, err
		}
		// saved is null if nothing was checkpointed before.
		body := struct {
			*session
			Saved *checkpointResult `json:"saved"`
		}{session: newSession(result.Session)}
		if result.Saved != nil {
			body.Saved = newCheckpointResult(result.Saved)
		}
		return ok(body), nil
	}))
}
