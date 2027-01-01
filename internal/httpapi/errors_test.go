package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/illumination-k/hakoniwa"
)

func TestClientText(t *testing.T) {
	t.Parallel()
	pod := hakoniwa.PodName(hakoniwa.SessionKey("acme", "x"), 3)
	for text, want := range map[string]string{
		"pod " + pod + " is not ready":                 "pod [internal] is not ready",
		"dial tcp 10.0.0.7:7071: connection refused":   "dial tcp [internal]: connection refused",
		"dial tcp [fd00::1]:7071: connection refused":  "dial tcp [internal]: connection refused",
		"s3: head acme/s-x/gens/1.json: status 1.2.34": "s3: head acme/s-[id]/gens/1.json: status 1.2.34",
	} {
		if got := clientText(text); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestErrors(t *testing.T) {
	t.Parallel()
	internal := errors.New(`Get "http://10.0.0.7:7071/exec": EOF`)
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: %w", hakoniwa.ErrSandboxUnavailable, internal), 503, "sandbox_unavailable"},
		{internal, 500, "internal"},
		{fmt.Errorf("%w: x", hakoniwa.ErrFenced), 503, "not_leader"},
		// What Exec returns when Destroy interrupts it.
		{fmt.Errorf("%w: %w", hakoniwa.ErrSessionDestroyed, hakoniwa.ErrSandboxUnavailable), 410, "session_destroyed"},
		{hakoniwa.ErrSessionPurging, 410, "session_purging"},
		{hakoniwa.ErrQuotaExceeded, 429, "quota_exceeded"},
		{hakoniwa.ErrTooManySandboxes, 429, "quota_exceeded"},
		{hakoniwa.ErrRebuilding, 503, "rebuilding"},
		{hakoniwa.ErrNotQuiescent, 409, "not_quiescent"},
		{hakoniwa.ErrGenerationCorrupt, 422, "generation_corrupt"},
		{context.DeadlineExceeded, 504, "timeout"},
	} {
		got := newAPIError(test.err, false)
		if got.status != test.status || got.Code != test.code {
			t.Errorf("%v: got %d %s, want %d %s", test.err, got.status, got.Code, test.status, test.code)
		}
		if strings.Contains(got.Message, "10.0.0.7") {
			t.Errorf("message reveals internals: %s", got.Message)
		}
	}
	if got := newAPIError(hakoniwa.ErrSessionPurging, true); got.status != 409 {
		t.Errorf("purging during ensure: status %d, want 409", got.status)
	}
	suspended := &hakoniwa.SuspendedError{Err: hakoniwa.ErrRollbackRequired, Reason: "pod_lost", HeadGen: 3}
	got := newAPIError(suspended, true)
	if got.Code != "rollback_required" || got.Details["reason"] != "pod_lost" || got.Details["clean"] != false || got.Details["head_gen"] != int64(3) {
		t.Errorf("suspended: %+v", got)
	}
}

func TestPastFailuresHideInternals(t *testing.T) {
	t.Parallel()
	sdk := errors.New("operation error S3: PutObject, bucket private-bucket: pods \"x\" is forbidden")
	for _, test := range []struct {
		err  error
		want string
	}{
		{sdk, "internal: internal error"},
		{fmt.Errorf("%w: start: %w", hakoniwa.ErrSandboxUnavailable, sdk), "sandbox_unavailable: " + hakoniwa.ErrSandboxUnavailable.Error()},
		{fmt.Errorf("%w: %w", context.DeadlineExceeded, sdk), "timeout: operation timed out"},
		{fmt.Errorf("%w: archive has 9 bytes", hakoniwa.ErrQuotaExceeded), "quota_exceeded: hakoniwa: quota exceeded: archive has 9 bytes"},
	} {
		s := newSession(&hakoniwa.Session{
			LastOp:            &hakoniwa.Operation{Status: hakoniwa.OpFailed, Err: test.err},
			LastCheckpointErr: test.err,
		})
		if s.LastOp.Error != test.want || s.LastCheckpointError == nil || *s.LastCheckpointError != test.want {
			t.Errorf("last_op.error = %q, last_checkpoint_error = %v, want %q", s.LastOp.Error, s.LastCheckpointError, test.want)
		}
	}
	s := newSession(&hakoniwa.Session{LastOp: &hakoniwa.Operation{Status: hakoniwa.OpSucceeded}})
	if s.LastOp.Error != "" || s.LastCheckpointError != nil {
		t.Errorf("errors after a success: %+v", s)
	}
}
