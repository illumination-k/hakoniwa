package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/fake"
	"github.com/illumination-k/hakoniwa/internal/httpapi"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

const (
	acmeKey  = "acme-key"
	otherKey = "other-key"
	path     = "/v1/sessions/thread-42"
)

// slowRuntime delays starting sandboxes until block is closed, if set.
type slowRuntime struct {
	*fake.Runtime
	block chan struct{}
}

func (r *slowRuntime) CreateSandbox(ctx context.Context, spec hakoniwa.SandboxSpec) (*hakoniwa.SandboxRef, error) {
	if r.block != nil {
		<-r.block
	}
	return r.Runtime.CreateSandbox(ctx, spec)
}

type env struct {
	t       *testing.T
	api     *httpapi.Server
	manager *hakoniwa.Manager
	runtime *slowRuntime
	handler http.Handler
}

func hash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// newEnv returns an API on a Manager on fakes. It is not ready yet.
func newEnv(t *testing.T) *env {
	t.Helper()
	return newSharedEnv(t, nil)
}

func newSharedEnv(t *testing.T, shared *hakoniwa.SharedConfig) *env {
	t.Helper()
	store := fake.NewStore()
	t.Cleanup(store.Close)
	runtime := &slowRuntime{Runtime: fake.NewRuntime(t.TempDir())}
	runtime.SharedDir = t.TempDir()
	t.Cleanup(func() { must(t, runtime.Close()) })
	manager, err := hakoniwa.New(hakoniwa.Config{
		States:  objstate.New(store),
		Objects: store,
		Runtime: runtime,
		Secret:  bytes.Repeat([]byte("s"), 32),
		Writer:  "test",
		Shared:  shared,
	})
	must(t, err)
	api, err := httpapi.New(map[string]string{"acme": hash(acmeKey), "other": hash(otherKey)})
	must(t, err)
	return &env{t: t, api: api, manager: manager, runtime: runtime, handler: api.Handler()}
}

func newReadyEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.api.SetManager(e.manager)
	return e
}

// run does the background work of the Manager until the test ends, and waits
// until lists work.
func (e *env) run() {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.manager.Run(ctx) }()
	e.t.Cleanup(func() {
		cancel()
		must(e.t, <-done)
	})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if status, _ := e.do(acmeKey, "GET", "/v1/sessions", ""); status == 200 {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatal("rebuilding does not end")
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type object = map[string]any

func (e *env) do(key, method, target, body string) (int, object) {
	e.t.Helper()
	req := httptest.NewRequestWithContext(e.t.Context(), method, target, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	recorder := httptest.NewRecorder()
	e.handler.ServeHTTP(recorder, req)
	content, err := io.ReadAll(recorder.Body)
	must(e.t, err)
	var decoded object
	if len(content) > 0 {
		if err := json.Unmarshal(content, &decoded); err != nil {
			e.t.Fatalf("%s %s: %v: %s", method, target, err, content)
		}
	}
	return recorder.Code, decoded
}

// want sends a request as acme and checks the status.
func (e *env) want(status int, method, target, body string) object {
	e.t.Helper()
	got, decoded := e.do(acmeKey, method, target, body)
	if got != status {
		e.t.Fatalf("%s %s %s: status %d, want %d: %v", method, target, body, got, status, decoded)
	}
	return decoded
}

// wantError is want for failures. It returns the details.
func (e *env) wantError(status int, code, method, target, body string) object {
	e.t.Helper()
	failure, _ := e.want(status, method, target, body)["error"].(object)
	if failure["code"] != code || failure["message"] == "" {
		e.t.Fatalf("%s %s %s: error %v, want %s", method, target, body, failure, code)
	}
	details, _ := failure["details"].(object)
	return details
}

func wantFields(t *testing.T, got, want object) {
	t.Helper()
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s = %v, want %v", name, got[name], value)
		}
	}
}

func TestSession(t *testing.T) {
	t.Parallel()
	e := newReadyEnv(t)
	e.wantError(404, "session_not_found", "GET", path, "")
	s := e.want(200, "PUT", path, `{"env":{"LANG":"C"},"labels":{"team":"x"}}`)
	if s["pod_deadline"] == nil {
		t.Error("pod_deadline is missing")
	}
	wantFields(t, s, object{"outcome": "created", "id": "thread-42", "state": "READY", "head_gen": 0.0, "template": "default"})
	wantFields(t, e.want(200, "PUT", path, `{"env":{"LANG":"C"}}`), object{"outcome": "unchanged", "incarnation": s["incarnation"]})
	e.wantError(409, "spec_conflict", "PUT", path, `{}`)
	e.wantError(409, "spec_conflict", "PUT", path, `{"env":{"LANG":"C"},"template":"large"}`)

	const command = `{"exec_id":"one","command":["sh","-c","cat >> file; cat file; exit 3"],"stdin":"aGk="}`
	for range 2 { // the repetition must not run it again
		r := e.want(200, "POST", path+"/exec", command)
		wantFields(t, r, object{"exec_id": "one", "status": "completed", "exit_code": 3.0, "stdout": "aGk="})
	}
	wantFields(t, e.want(200, "GET", path+"/execs/one", ""), object{"status": "completed"})
	e.wantError(404, "exec_not_found", "GET", path+"/execs/two", "")

	wantFields(t, e.want(200, "POST", path+"/checkpoints", ""), object{"gen": 1.0, "unchanged": false})
	wantFields(t, e.want(200, "POST", path+"/checkpoints", ""), object{"gen": 1.0, "unchanged": true})
	e.want(200, "POST", path+"/exec", `{"command":["sh","-c","echo more >> file"]}`)
	r := e.want(200, "POST", path+"/restore", `{"gen":1}`)
	wantFields(t, r, object{"state": "READY", "head_gen": 1.0})
	saved, _ := r["saved"].(object)
	wantFields(t, saved, object{"gen": 2.0})
	wantFields(t, e.want(200, "POST", path+"/restore", `{"gen":"head","keep_current":false}`), object{"head_gen": 1.0, "saved": nil})
	e.wantError(404, "generation_not_found", "POST", path+"/restore", `{"gen":9}`)

	list, _ := e.want(200, "GET", path+"/generations", "")["generations"].([]any)
	if len(list) != 2 {
		t.Fatalf("generations = %v", list)
	}
	newest, _ := list[0].(object)
	wantFields(t, newest, object{"gen": 2.0, "parent_gen": 1.0, "kind": "pre_restore"})

	e.want(204, "DELETE", path, "")
	wantFields(t, e.want(200, "GET", path, ""), object{"state": "DESTROYED", "pod_deadline": nil})
	e.wantError(409, "session_destroyed", "PUT", path, `{"env":{"LANG":"C"}}`)
	e.wantError(410, "session_destroyed", "POST", path+"/exec", `{"command":["true"]}`)
	s = e.want(200, "PUT", path, `{"env":{"LANG":"C"},"on_destroyed":"reattach"}`)
	wantFields(t, s, object{"outcome": "reattached", "head_gen": 1.0})
	e.want(204, "DELETE", path+"?retain_seconds=0", "")
	e.wantError(404, "session_not_found", "GET", path, "")
}

func TestList(t *testing.T) {
	t.Parallel()
	e := newReadyEnv(t)
	e.wantError(503, "rebuilding", "GET", "/v1/sessions", "")
	e.run()
	for _, id := range []string{"a", "b"} {
		e.want(200, "PUT", "/v1/sessions/"+id, "")
	}
	e.want(204, "DELETE", "/v1/sessions/b", "")
	for query, want := range map[string]int{"": 2, "?phase=READY": 1, "?phase=DESTROYED": 1, "?phase=PURGING": 0} {
		sessions, ok := e.want(200, "GET", "/v1/sessions"+query, "")["sessions"].([]any)
		if !ok || len(sessions) != want {
			t.Errorf("%q lists %v, want %d", query, sessions, want)
		}
	}
	e.wantError(400, "invalid_argument", "GET", "/v1/sessions?phase=ready", "")
}

func TestInvalidRequests(t *testing.T) {
	t.Parallel()
	e := newReadyEnv(t)
	for _, test := range []struct{ method, target, body string }{
		{"PUT", "/v1/sessions/-bad", ""},
		{"PUT", path, "{"},
		{"PUT", path, `{"templat":"default"}`},
		{"PUT", path, `{"template":"large"}`},
		{"PUT", path, `{"env":{"HK_POD_TOKEN":"x"}}`},
		{"PUT", path, `{"env":{"A=B":"x"}}`},
		{"PUT", path, `{"env":{"A":"` + strings.Repeat("x", 32<<10) + `"}}`},
		{"PUT", path, `{"labels":{"a":"` + strings.Repeat("x", 4<<10) + `"}}`},
		{"PUT", path, `{"on_destroyed":"maybe"}`},
		{"PUT", path, `{"wait_seconds":0}`},
		{"PUT", path, `{"wait_seconds":61}`},
		{"PUT", path, `{"idle_timeout_seconds":1}`},
		{"POST", path + "/exec", `{}`},
		{"POST", path + "/restore", `{}`},
		{"POST", path + "/restore", `{"gen":null}`},
		{"POST", path + "/restore", `{"gen":-1}`},
		{"POST", path + "/restore", `{"gen":"latest"}`},
		{"DELETE", path + "?retain_seconds=604801", ""},
		{"DELETE", path + "?retain_seconds=9223372036854775807", ""},
		{"DELETE", path + "?retain_seconds=x", ""},
	} {
		e.wantError(400, "invalid_argument", test.method, test.target, test.body)
	}
	e.wantError(413, "request_too_large", "POST", path+"/exec", `{"stdin":"`+strings.Repeat("A", 3<<20)+`"}`)
	e.wantError(404, "no_such_endpoint", "GET", "/v2", "")
	// None of this may have left a session behind.
	e.wantError(404, "session_not_found", "GET", path, "")
}

func TestNamespacesAreSeparate(t *testing.T) {
	t.Parallel()
	e := newReadyEnv(t)
	e.run()
	e.want(200, "PUT", path, "")
	for _, request := range [][2]string{
		{"GET", path},
		{"DELETE", path},
		{"GET", path + "/generations"},
		{"POST", path + "/checkpoints"},
	} {
		if status, body := e.do(otherKey, request[0], request[1], ""); status != 404 {
			t.Errorf("%s %s as another namespace: %d %v", request[0], request[1], status, body)
		}
	}
	if _, body := e.do(otherKey, "GET", "/v1/sessions", ""); len(body["sessions"].([]any)) != 0 {
		t.Errorf("another namespace lists %v", body)
	}
	for _, key := range []string{"", "wrong", hash(acmeKey)} {
		if status, _ := e.do(key, "GET", path, ""); status != 401 {
			t.Errorf("key %q: status %d, want 401", key, status)
		}
	}
}

func TestNotLeader(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.wantError(503, "not_leader", "GET", path, "")
	for target, want := range map[string]int{"/healthz": 200, "/readyz": 503} {
		if status, _ := e.do("", "GET", target, ""); status != want {
			t.Errorf("%s: status %d, want %d", target, status, want)
		}
	}
	readyz := func(want int) {
		t.Helper()
		if status, _ := e.do("", "GET", "/readyz", ""); status != want {
			t.Errorf("/readyz: status %d, want %d", status, want)
		}
	}
	e.api.SetManager(e.manager)
	readyz(503) // still rebuilding
	e.run()
	readyz(200)
	e.api.SetManager(nil)
	readyz(503)
	e.wantError(503, "not_leader", "GET", path, "")
}

func TestSandboxLimit(t *testing.T) {
	t.Parallel()
	e := newReadyEnv(t)
	for i := range 20 {
		e.want(200, "PUT", fmt.Sprint("/v1/sessions/s", i), "")
	}
	wantFields(t, e.wantError(429, "quota_exceeded", "PUT", path, ""), object{"scope": "namespace", "limit": 20.0, "current": 20.0})
}

// An operation that takes longer than the client waits goes on, and its
// outcome can be found out.
func TestPending(t *testing.T) {
	t.Parallel()
	e := newReadyEnv(t)
	e.runtime.block = make(chan struct{})
	s := e.want(202, "PUT", path, `{"wait_seconds":1}`)
	wantFields(t, s, object{"state": "PROVISIONING", "outcome": nil})
	if op, _ := s["current_op"].(object); op["type"] != "ensure" || op["status"] != "running" {
		t.Errorf("current_op = %v", op)
	}
	e.wantError(409, "session_busy", "POST", path+"/exec", `{"command":["true"]}`)
	close(e.runtime.block)
	e.want(200, "PUT", path, "")

	r := e.want(202, "POST", path+"/exec", `{"command":["sh","-c","sleep 2; echo done"],"wait_seconds":1}`)
	wantFields(t, r, object{"status": "running"})
	id, _ := r["exec_id"].(string)
	wantFields(t, e.want(200, "GET", path+"/execs/"+id, ""), object{"status": "running"})
	deadline := time.Now().Add(20 * time.Second)
	for r["status"] == "running" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		r = e.want(200, "GET", path+"/execs/"+id, "")
	}
	wantFields(t, r, object{"status": "completed", "stdout": "ZG9uZQo="})
}

func TestCancelExec(t *testing.T) {
	t.Parallel()
	e := newReadyEnv(t)
	e.want(200, "PUT", path, "")
	r := e.want(202, "POST", path+"/exec", `{"exec_id":"one","command":["sh","-c","echo out; exec sleep 1000"],"wait_seconds":1}`)
	wantFields(t, r, object{"status": "running"})
	wantFields(t, e.want(200, "GET", path+"/execs/one", ""), object{"status": "running", "stdout": "b3V0Cg=="})
	for range 2 {
		wantFields(t, e.want(200, "POST", path+"/execs/one/cancel", ""), object{"status": "canceled", "stdout": "b3V0Cg=="})
	}
	e.wantError(404, "exec_not_found", "POST", path+"/execs/two/cancel", "")
}

func TestNewRefusesKeys(t *testing.T) {
	t.Parallel()
	for name, keys := range map[string]map[string]string{
		"none":      nil,
		"not hash":  {"acme": acmeKey},
		"namespace": {"Acme": hash(acmeKey)},
		"shared":    {"acme": hash(acmeKey), "other": hash(acmeKey)},
	} {
		if _, err := httpapi.New(keys); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// Callers need it to mount the directory, and without the volume there is none.
func TestSharedSubPath(t *testing.T) {
	t.Parallel()
	for _, shared := range []*hakoniwa.SharedConfig{nil, {}} {
		e := newSharedEnv(t, shared)
		e.api.SetManager(e.manager)
		created := e.want(200, "PUT", path, "{}")
		var want any
		if shared != nil {
			want = fmt.Sprintf("sessions/%s/%s/shared", hakoniwa.SessionKey("acme", "thread-42"), created["incarnation"])
		}
		if got := e.want(200, "GET", path, ""); created["shared_subpath"] != want || got["shared_subpath"] != want {
			t.Errorf("shared_subpath = %v, then %v, want %v", created["shared_subpath"], got["shared_subpath"], want)
		}
	}
}
