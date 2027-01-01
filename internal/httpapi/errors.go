package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/redact"
)

// errEmptyBody is what decoding an empty body returns.
var errEmptyBody = io.EOF

// apiError is the body of every failure, as {"error": apiError}.
type apiError struct {
	status  int
	Code    string `json:"code"`
	Message string `json:"message"`
	// Retryable means that the same request may succeed later.
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func invalid(message string) error {
	return &apiError{status: http.StatusBadRequest, Code: "invalid_argument", Message: message}
}

var errNotLeader = &apiError{
	status:    http.StatusServiceUnavailable,
	Code:      "not_leader",
	Message:   "this server is not the active one",
	Retryable: true,
}

// internals matches names of Pods and network addresses.
var internals = regexp.MustCompile(`hk-[0-9a-f]{32}-e[0-9]+|\b[0-9]{1,3}(\.[0-9]{1,3}){3}(:[0-9]+)?\b|\[[0-9a-fA-F:]+\]:[0-9]+`)

// clientText makes the text of an error fit for clients.
func clientText(s string) string {
	return internals.ReplaceAllString(redact.String(s), "[internal]")
}

// kinds maps errors to what the client sees. The first match counts, so
// specific errors come before what they wrap, and causes before effects.
var kinds = []struct {
	err       error
	status    int
	code      string
	retryable bool
}{
	{hakoniwa.ErrFenced, http.StatusServiceUnavailable, "not_leader", true},
	{hakoniwa.ErrRebuilding, http.StatusServiceUnavailable, "rebuilding", true},
	{hakoniwa.ErrExecNotFound, http.StatusNotFound, "exec_not_found", false},
	{hakoniwa.ErrGenerationNotFound, http.StatusNotFound, "generation_not_found", false},
	{hakoniwa.ErrSessionDestroyed, http.StatusGone, "session_destroyed", false},
	{hakoniwa.ErrSessionPurging, http.StatusGone, "session_purging", false},
	{hakoniwa.ErrSessionSuspended, http.StatusConflict, "session_suspended", false},
	{hakoniwa.ErrRollbackRequired, http.StatusConflict, "rollback_required", false},
	{hakoniwa.ErrSpecConflict, http.StatusConflict, "spec_conflict", false},
	{hakoniwa.ErrSessionBusy, http.StatusConflict, "session_busy", true},
	{hakoniwa.ErrNotQuiescent, http.StatusConflict, "not_quiescent", true},
	{hakoniwa.ErrTooManySandboxes, http.StatusTooManyRequests, "quota_exceeded", true},
	{hakoniwa.ErrQuotaExceeded, http.StatusTooManyRequests, "quota_exceeded", false},
	{hakoniwa.ErrGenerationCorrupt, http.StatusUnprocessableEntity, "generation_corrupt", false},
	{hakoniwa.ErrInvalidID, http.StatusBadRequest, "invalid_argument", false},
	{hakoniwa.ErrInvalidArgument, http.StatusBadRequest, "invalid_argument", false},
	{hakoniwa.ErrSandboxUnavailable, http.StatusServiceUnavailable, "sandbox_unavailable", true},
}

// failureText describes the failure of an earlier operation like the response
// to that operation did, so it hides the same details.
func failureText(err error) string {
	if err == nil {
		return ""
	}
	return newAPIError(err, false).Error()
}

// newAPIError hides the details of failures that are not the client's doing;
// they are in the log.
func newAPIError(err error, ensuring bool) *apiError {
	if e, ok := errors.AsType[*apiError](err); ok {
		return e
	}
	for _, kind := range kinds {
		if !errors.Is(err, kind.err) {
			continue
		}
		e := &apiError{status: kind.status, Code: kind.code, Message: clientText(err.Error()), Retryable: kind.retryable}
		if e.status >= http.StatusInternalServerError {
			e.Message = kind.err.Error()
		}
		// The session could be brought back or recreated, so this is not final.
		if ensuring && e.status == http.StatusGone {
			e.status = http.StatusConflict
		}
		if s, ok := errors.AsType[*hakoniwa.SuspendedError](err); ok {
			e.Details = map[string]any{
				"reason":          s.Reason,
				"clean":           s.Clean,
				"head_gen":        s.HeadGen,
				"head_created_at": s.HeadCreatedAt,
			}
		}
		if s, ok := errors.AsType[*hakoniwa.TooManySandboxesError](err); ok {
			e.Details = map[string]any{"scope": "namespace", "limit": s.Limit, "current": s.Current}
		}
		return e
	}
	// Anything more specific was matched above, in particular ErrExecNotFound.
	if errors.Is(err, hakoniwa.ErrNotFound) {
		return &apiError{status: http.StatusNotFound, Code: "session_not_found", Message: "session does not exist"}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &apiError{status: http.StatusGatewayTimeout, Code: "timeout", Message: "operation timed out", Retryable: true}
	}
	return &apiError{status: http.StatusInternalServerError, Code: "internal", Message: "internal error"}
}
