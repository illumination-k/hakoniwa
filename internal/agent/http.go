package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// Handler serves the protocol described in package agentapi.
func (a *Agent) Handler() http.Handler {
	signed := http.NewServeMux()
	signed.Handle("GET /status", handle(func(context.Context, *http.Request, noBody) (any, error) {
		return a.status(), nil
	}))
	signed.Handle("POST /exec", handle(func(ctx context.Context, _ *http.Request, req agentapi.ExecRequest) (any, error) {
		return a.exec(ctx, req)
	}))
	signed.Handle("GET /execs/{exec_id}", handle(func(_ context.Context, r *http.Request, _ noBody) (any, error) {
		return a.getExecByID(r.PathValue("exec_id"))
	}))
	signed.Handle("POST /execs/{exec_id}/cancel", handle(func(ctx context.Context, r *http.Request, _ noBody) (any, error) {
		return a.cancelExec(ctx, r.PathValue("exec_id"))
	}))
	signed.Handle("POST /checkpoints/prepare", handle(func(ctx context.Context, _ *http.Request, req agentapi.PrepareRequest) (any, error) {
		return a.prepare(ctx, req)
	}))
	signed.Handle("POST /checkpoints/{op_id}/commit-upload", handle(func(ctx context.Context, r *http.Request, req agentapi.UploadRequest) (any, error) {
		return struct{}{}, a.commitUpload(ctx, r.PathValue("op_id"), req)
	}))
	signed.Handle("POST /checkpoints/{op_id}/finish", handle(func(_ context.Context, r *http.Request, _ noBody) (any, error) {
		return struct{}{}, protocolError(a.workspace.Discard(r.PathValue("op_id")))
	}))
	signed.Handle("POST /restore", handle(func(ctx context.Context, _ *http.Request, req agentapi.RestoreRequest) (any, error) {
		return struct{}{}, a.restore(ctx, req)
	}))

	return authenticated(a.config.Credentials, signed)
}

// authenticated serves signed to requests with the credentials only.
func authenticated(credentials agentapi.Credentials, signed http.Handler) http.Handler {
	mux := http.NewServeMux()
	// Kubernetes probes cannot sign, and this reveals nothing.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { respond(w, http.StatusOK, struct{}{}) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !credentials.Verify(r.Header) {
			fail(w, &agentapi.Error{Status: http.StatusUnauthorized, Code: agentapi.CodeUnauthorized, Message: "not signed for this sandbox"})
			return
		}
		signed.ServeHTTP(w, r)
	})
	return mux
}

// noBody is the request type of endpoints without a request body.
type noBody struct{}

func handle[Req any](f func(context.Context, *http.Request, Req) (any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if _, ok := any(req).(noBody); !ok {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, agentapi.MaxBodyBytes)).Decode(&req); err != nil {
				if _, large := errors.AsType[*http.MaxBytesError](err); large {
					fail(w, tooLarge("request is too large"))
				} else {
					fail(w, badRequest("request is not valid JSON"))
				}
				return
			}
		}
		resp, err := f(r.Context(), r, req)
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, http.StatusOK, resp)
	})
}

func fail(w http.ResponseWriter, err error) {
	failure, ok := errors.AsType[*agentapi.Error](err)
	if !ok {
		failure = &agentapi.Error{Status: http.StatusInternalServerError, Code: agentapi.CodeInternal, Message: err.Error()}
	}
	respond(w, failure.Status, failure)
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Warn("write response", "error", err)
	}
}

func badRequest(message string) error {
	return &agentapi.Error{Status: http.StatusBadRequest, Code: agentapi.CodeBadRequest, Message: message}
}

func tooLarge(message string) error {
	return &agentapi.Error{Status: http.StatusRequestEntityTooLarge, Code: agentapi.CodeTooLarge, Message: message}
}

func corrupt(message string) error {
	return &agentapi.Error{Status: http.StatusUnprocessableEntity, Code: agentapi.CodeCorrupt, Message: message}
}
