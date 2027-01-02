package hakoniwa_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

var errInjected = errors.New("injected fault")

// Calls that can be made to fail.
const (
	callW1            = "W1"
	callW2            = "W2"
	callEnd           = "record the end"
	callCommit        = "commit the manifest"
	callDeleteGen     = "delete a manifest"
	callDeleteSession = "delete the session"
	callPresignPut    = "presign an upload"
	callPresignGet    = "presign a download"
	callHead          = "verify the upload"
	callDeleteArchive = "delete an archive"
	callCreate        = "create a sandbox"
	callDelete        = "delete a sandbox"
	callListSessions  = "list the sessions"
	callGet           = "read a document"
	callList          = "list the objects"
	callAgent         = "reach an agent"
)

// faults makes calls fail.
type faults struct {
	mu   sync.Mutex
	next string
	lost bool
	// before runs ahead of a call.
	before map[string]func()
	// hide makes the list of sandboxes empty.
	hide atomic.Bool
	// deaf makes all agents unreachable.
	deaf atomic.Bool
	// lying makes agents report a negative file_count.
	lying atomic.Bool
}

// fail makes the next call of that name fail, either without an effect or,
// if lost, by losing the response.
func (f *faults) fail(call string, lost bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next, f.lost = call, lost
}

func (f *faults) hook(call string, before func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before = map[string]func(){call: before}
}

func (f *faults) pending() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.next != ""
}

func (f *faults) call(name string, do func() error) error {
	f.mu.Lock()
	before := f.before[name]
	fail, lost := f.next == name, f.lost
	if fail {
		f.next = ""
	}
	f.mu.Unlock()
	if before != nil {
		before()
	}
	if fail && !lost {
		return errInjected
	}
	err := do()
	if fail && err == nil {
		return errInjected
	}
	return err
}

func call[T any](f *faults, name string, do func() (T, error)) (T, error) {
	var result T
	err := f.call(name, func() error {
		r, err := do()
		if err == nil {
			result = r
		}
		return err
	})
	if err != nil {
		var none T
		return none, err
	}
	return result, nil
}

type faultyStates struct {
	hakoniwa.StateStore
	faults *faults
}

func (s faultyStates) AppendState(ctx context.Context, namespace, id string, rec *hakoniwa.SessionRecord) error {
	name := callW1
	switch {
	case rec.Phase == hakoniwa.PhaseDestroyed || rec.Phase == hakoniwa.PhasePurging:
		name = callEnd
	case rec.EpochActive == rec.EpochIssued:
		name = callW2
	}
	return s.faults.call(name, func() error { return s.StateStore.AppendState(ctx, namespace, id, rec) })
}

func (s faultyStates) CommitGeneration(ctx context.Context, namespace, id string, m *hakoniwa.Manifest) error {
	return s.faults.call(callCommit, func() error { return s.StateStore.CommitGeneration(ctx, namespace, id, m) })
}

func (s faultyStates) DeleteGeneration(ctx context.Context, namespace, id string, gen int64) error {
	return s.faults.call(callDeleteGen, func() error { return s.StateStore.DeleteGeneration(ctx, namespace, id, gen) })
}

func (s faultyStates) DeleteSession(ctx context.Context, namespace, id string) error {
	return s.faults.call(callDeleteSession, func() error { return s.StateStore.DeleteSession(ctx, namespace, id) })
}

func (s faultyStates) ListSessions(ctx context.Context, namespace string) ([]string, error) {
	return call(s.faults, callListSessions, func() ([]string, error) { return s.StateStore.ListSessions(ctx, namespace) })
}

type faultyBucket struct {
	objstate.Bucket
	faults *faults
}

func (b faultyBucket) Get(ctx context.Context, key string) ([]byte, error) {
	return call(b.faults, callGet, func() ([]byte, error) { return b.Bucket.Get(ctx, key) })
}

type faultyObjects struct {
	hakoniwa.ObjectStore
	faults *faults
}

func (o faultyObjects) PresignPut(ctx context.Context, key string, sum []byte, size int64, ttl time.Duration) (*hakoniwa.PresignedRequest, error) {
	return call(o.faults, callPresignPut, func() (*hakoniwa.PresignedRequest, error) {
		return o.ObjectStore.PresignPut(ctx, key, sum, size, ttl)
	})
}

func (o faultyObjects) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return call(o.faults, callPresignGet, func() (string, error) { return o.ObjectStore.PresignGet(ctx, key, ttl) })
}

func (o faultyObjects) Head(ctx context.Context, key string) (*hakoniwa.ObjectInfo, error) {
	return call(o.faults, callHead, func() (*hakoniwa.ObjectInfo, error) { return o.ObjectStore.Head(ctx, key) })
}

func (o faultyObjects) List(ctx context.Context, prefix string) ([]hakoniwa.ObjectInfo, error) {
	return call(o.faults, callList, func() ([]hakoniwa.ObjectInfo, error) { return o.ObjectStore.List(ctx, prefix) })
}

func (o faultyObjects) Delete(ctx context.Context, key string) error {
	return o.faults.call(callDeleteArchive, func() error { return o.ObjectStore.Delete(ctx, key) })
}

type faultyRuntime struct {
	hakoniwa.Runtime
	faults *faults
}

func (r faultyRuntime) CreateSandbox(ctx context.Context, spec hakoniwa.SandboxSpec) (*hakoniwa.SandboxRef, error) {
	return call(r.faults, callCreate, func() (*hakoniwa.SandboxRef, error) { return r.Runtime.CreateSandbox(ctx, spec) })
}

func (r faultyRuntime) ListSandboxes(ctx context.Context) ([]*hakoniwa.SandboxRef, error) {
	if r.faults.hide.Load() {
		return nil, nil
	}
	return r.Runtime.ListSandboxes(ctx)
}

func (r faultyRuntime) AgentClient(ref *hakoniwa.SandboxRef) (client *http.Client, baseURL string, err error) {
	if r.faults.deaf.Load() {
		return nil, "", errInjected
	}
	err = r.faults.call(callAgent, func() error {
		client, baseURL, err = r.Runtime.AgentClient(ref)
		return err
	})
	if err == nil && r.faults.lying.Load() {
		client = &http.Client{Transport: lyingAgent{client.Transport}}
	}
	return client, baseURL, err
}

// lyingAgent changes what the agent says about its archives.
type lyingAgent struct{ http.RoundTripper }

var fileCount = regexp.MustCompile(`"file_count":[0-9]+`)

func (a lyingAgent) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := a.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.Join(err, resp.Body.Close())
	}
	body = fileCount.ReplaceAll(body, []byte(`"file_count":-1`))
	resp.ContentLength = int64(len(body))
	resp.Header.Del("Content-Length")
	original := resp.Body
	resp.Body = struct {
		io.Reader
		io.Closer
	}{bytes.NewReader(body), original}
	return resp, nil
}

func (r faultyRuntime) DeleteSandbox(ctx context.Context, ref *hakoniwa.SandboxRef) error {
	return r.faults.call(callDelete, func() error { return r.Runtime.DeleteSandbox(ctx, ref) })
}
