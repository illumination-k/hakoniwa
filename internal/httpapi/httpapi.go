// Package httpapi serves the operations of a hakoniwa.Manager as a JSON API.
//
//	PUT    /v1/sessions/{id}                  ensure
//	GET    /v1/sessions/{id}                  describe
//	GET    /v1/sessions?phase=                list
//	DELETE /v1/sessions/{id}?retain_seconds=  destroy
//	POST   /v1/sessions/{id}/exec             run a command
//	GET    /v1/sessions/{id}/execs/{exec_id}  result of a command
//	POST   /v1/sessions/{id}/execs/{exec_id}/cancel  kill a command
//	POST   /v1/sessions/{id}/checkpoints      checkpoint
//	GET    /v1/sessions/{id}/generations      list generations
//	POST   /v1/sessions/{id}/restore          restore
//	GET    /healthz, /readyz                  probes, without authentication
//
// An API key belongs to one namespace, and everything else does not exist for
// its holder. Operations wait up to wait_seconds (1 to 60, default 60; in the
// body, or in the query for DELETE). If that is not enough, the answer is 202
// with the current state and the operation goes on.
package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/illumination-k/hakoniwa"
)

const (
	// maxRequestBytes fits the largest stdin as base64.
	maxRequestBytes = 2 << 20
	maxWait         = 60 * time.Second
	// describeTimeout limits finding out the state for a 202.
	describeTimeout = 5 * time.Second
)

// Server is the HTTP side of the API. It answers 503 while it has no Manager.
type Server struct {
	namespaces map[[sha256.Size]byte]string
	manager    atomic.Pointer[hakoniwa.Manager]
}

// New returns a Server. keys maps namespaces to the hex SHA-256 of their API
// key.
func New(keys map[string]string) (*Server, error) {
	s := &Server{namespaces: map[[sha256.Size]byte]string{}}
	for namespace, encoded := range keys {
		if err := hakoniwa.ValidateNamespace(namespace); err != nil {
			return nil, err
		}
		hash, err := hex.DecodeString(encoded)
		if err != nil || len(hash) != sha256.Size {
			return nil, fmt.Errorf("httpapi: API key of %s is not a hex SHA-256", namespace)
		}
		key := [sha256.Size]byte(hash)
		if other, ok := s.namespaces[key]; ok {
			return nil, fmt.Errorf("httpapi: %s and %s have the same API key", other, namespace)
		}
		s.namespaces[key] = namespace
	}
	if len(s.namespaces) == 0 {
		return nil, errors.New("httpapi: no API keys")
	}
	return s, nil
}

// SetManager sets what serves the requests from now on, or nothing if m is nil.
func (s *Server) SetManager(m *hakoniwa.Manager) { s.manager.Store(m) }

// call is an authenticated request.
type call struct {
	*hakoniwa.Manager
	namespace string
	id        string
	request   *http.Request
	writer    http.ResponseWriter
}

// response is what an endpoint answers unless it fails.
type response struct {
	status int
	body   any // nil for none
}

func ok(body any) *response { return &response{http.StatusOK, body} }

// Handler returns the API.
func (s *Server) Handler() http.Handler {
	api := http.NewServeMux()
	for pattern, endpoint := range map[string]func(*call) (*response, error){
		"PUT /v1/sessions/{id}":                         ensure,
		"GET /v1/sessions/{id}":                         get,
		"GET /v1/sessions":                              list,
		"DELETE /v1/sessions/{id}":                      destroy,
		"POST /v1/sessions/{id}/exec":                   exec,
		"GET /v1/sessions/{id}/execs/{exec_id}":         getExec,
		"POST /v1/sessions/{id}/execs/{exec_id}/cancel": cancelExec,
		"POST /v1/sessions/{id}/checkpoints":            checkpoint,
		"GET /v1/sessions/{id}/generations":             generations,
		"POST /v1/sessions/{id}/restore":                restore,
		"/": func(*call) (*response, error) {
			return nil, &apiError{status: http.StatusNotFound, Code: "no_such_endpoint", Message: "no such endpoint"}
		},
	} {
		api.Handle(pattern, s.handle(endpoint))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if m := s.manager.Load(); m == nil || !m.Ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	mux.Handle("/", api)
	return mux
}

func (s *Server) handle(endpoint func(*call) (*response, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		c := &call{id: r.PathValue("id"), request: r, writer: w}
		resp, err := s.serve(c, endpoint)
		if err != nil {
			failure := newAPIError(err, r.Method == http.MethodPut)
			if failure.Retryable {
				w.Header().Set("Retry-After", "1")
			}
			resp = &response{failure.status, map[string]any{"error": failure}}
		}
		if resp.body == nil {
			w.WriteHeader(resp.status)
		} else {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.status)
			if writeErr := json.NewEncoder(w).Encode(resp.body); writeErr != nil {
				slog.Warn("write response", "error", writeErr)
			}
		}
		// The path is not logged, as it has the session ID.
		attributes := []any{
			"method", r.Method, "route", r.Pattern, "status", resp.status,
			"duration_ms", time.Since(start).Milliseconds(), "namespace", c.namespace,
		}
		if c.id != "" && c.namespace != "" {
			attributes = append(attributes, "session_key", hakoniwa.SessionKey(c.namespace, c.id))
		}
		if err != nil {
			attributes = append(attributes, "error", err)
		}
		slog.Info("request", attributes...)
	})
}

func (s *Server) serve(c *call, endpoint func(*call) (*response, error)) (*response, error) {
	namespace, ok := s.authenticate(c.request)
	if !ok {
		c.writer.Header().Set("WWW-Authenticate", "Bearer")
		return nil, &apiError{status: http.StatusUnauthorized, Code: "unauthorized", Message: "missing or unknown API key"}
	}
	c.namespace = namespace
	if c.Manager = s.manager.Load(); c.Manager == nil {
		return nil, errNotLeader
	}
	return endpoint(c)
}

// authenticate looks up the hash of the key, so timing reveals nothing about
// the keys themselves.
func (s *Server) authenticate(r *http.Request) (namespace string, ok bool) {
	scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || key == "" {
		return "", false
	}
	namespace, ok = s.namespaces[sha256.Sum256([]byte(key))]
	return namespace, ok
}

// decode reads the request body, which may be missing. Unknown fields are
// refused: ignoring a misspelled keep_current could lose data.
func (c *call) decode(v any) error {
	content := http.MaxBytesReader(c.writer, c.request.Body, maxRequestBytes)
	decoder := json.NewDecoder(content)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(v)
	if _, large := errors.AsType[*http.MaxBytesError](err); large {
		return &apiError{status: http.StatusRequestEntityTooLarge, Code: "request_too_large", Message: "request body is too large"}
	}
	if err != nil && !errors.Is(err, errEmptyBody) {
		return invalid("request body: " + err.Error())
	}
	return nil
}

// waited runs an operation and returns its response, or nil if it takes longer
// than the client wants to wait. The operation does not depend on the request:
// it goes on without the client.
func (c *call) waited(seconds *int64, operation func(context.Context) (*response, error)) (*response, error) {
	wait := maxWait
	if seconds != nil {
		if *seconds < 1 || *seconds > int64(maxWait/time.Second) {
			return nil, invalid("wait_seconds is not between 1 and 60")
		}
		wait = time.Duration(*seconds) * time.Second
	}
	type outcome struct {
		resp *response
		err  error
	}
	done := make(chan outcome, 1)
	ctx := context.WithoutCancel(c.request.Context())
	go func() {
		resp, err := operation(ctx)
		done <- outcome{resp, err}
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case o := <-done:
		return o.resp, o.err
	case <-timer.C:
		return nil, nil
	case <-c.request.Context().Done():
		return nil, c.request.Context().Err()
	}
}

// pending describes the session while an operation is in progress.
func (c *call) pending() *response {
	ctx, cancel := context.WithTimeout(c.request.Context(), describeTimeout)
	defer cancel()
	body := &session{ID: c.id}
	if s, err := c.Get(ctx, c.namespace, c.id); err == nil {
		body = newSession(s)
	}
	return &response{http.StatusAccepted, body}
}
