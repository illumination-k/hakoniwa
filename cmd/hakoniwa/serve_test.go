package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/fake"
	"github.com/illumination-k/hakoniwa/internal/httpapi"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

// start runs a server against a fake cluster and returns its URL and what run
// returns.
func start(ctx context.Context, t *testing.T, cluster *kubefake.Clientset, identity string) (url string, result <-chan error) {
	t.Helper()
	store := fake.NewStore()
	t.Cleanup(store.Close)
	sandboxes := fake.NewRuntime(t.TempDir())
	t.Cleanup(func() { _ = sandboxes.Close() })
	api, err := httpapi.New(map[string]string{"acme": strings.Repeat("ab", 32)})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{
		api:      api,
		listener: listener,
		manager: hakoniwa.Config{
			States:  objstate.New(store),
			Objects: store,
			Runtime: sandboxes,
			Secret:  bytes.Repeat([]byte("s"), 32),
			Writer:  identity,
		},
		lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Namespace: "system", Name: "server"},
			Client:     cluster.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
		},
		// The Lease stores whole seconds.
		leaseDuration: 2 * time.Second,
		renewDeadline: time.Second,
		retryPeriod:   100 * time.Millisecond,
	}
	done := make(chan error, 1)
	go func() { done <- s.run(ctx) }()
	return "http://" + listener.Addr().String(), done
}

func ready(t *testing.T, url string) bool {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/readyz", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitReady(t *testing.T, url string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ready(t, url); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("server does not become ready")
		}
	}
}

func wait(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("server does not stop")
		return nil
	}
}

func TestOnlyOneServerLeads(t *testing.T) {
	t.Parallel()
	cluster := kubefake.NewClientset()
	firstCtx, stopFirst := context.WithCancel(t.Context())
	defer stopFirst()
	secondCtx, stopSecond := context.WithCancel(t.Context())
	defer stopSecond()
	first, firstResult := start(firstCtx, t, cluster, "first")
	waitReady(t, first)
	second, secondResult := start(secondCtx, t, cluster, "second")
	time.Sleep(3 * time.Second) // longer than the Lease would last if it were not renewed
	if ready(t, second) {
		t.Fatal("two servers are ready")
	}
	stopFirst()
	if err := wait(t, firstResult); err != nil {
		t.Errorf("first server: %v", err)
	}
	waitReady(t, second)
	stopSecond()
	if err := wait(t, secondResult); err != nil {
		t.Errorf("second server: %v", err)
	}
}

func TestLostLeaseStopsTheServer(t *testing.T) {
	t.Parallel()
	cluster := kubefake.NewClientset()
	var broken atomic.Bool
	cluster.PrependReactor("*", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return broken.Load(), nil, errors.New("unreachable")
	})
	url, result := start(t.Context(), t, cluster, "only")
	waitReady(t, url)
	broken.Store(true)
	if err := wait(t, result); !errors.Is(err, errLeaseLost) {
		t.Errorf("error = %v, want errLeaseLost", err)
	}
	if ready(t, url) {
		t.Error("the server still answers")
	}
}

func TestStopLeading(t *testing.T) {
	t.Parallel()
	api, err := httpapi.New(map[string]string{"acme": strings.Repeat("ab", 32)})
	if err != nil {
		t.Fatal(err)
	}
	store := fake.NewStore()
	t.Cleanup(store.Close)
	manager, err := hakoniwa.New(hakoniwa.Config{
		States: objstate.New(store), Objects: store, Runtime: fake.NewRuntime(t.TempDir()),
		Secret: bytes.Repeat([]byte("s"), 32), Writer: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	answer := func() int {
		recorder := httptest.NewRecorder()
		api.Handler().ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", http.NoBody))
		return recorder.Code
	}
	s := &server{api: api}
	ctx, cancel := context.WithCancel(t.Context())
	if !s.startLeading(ctx, manager) {
		t.Fatal("does not lead")
	}
	runCtx, stopRun := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- manager.Run(runCtx) }()
	for deadline := time.Now().Add(10 * time.Second); answer() != http.StatusOK; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("does not become ready")
		}
	}
	cancel()
	s.stopLeading()
	if got := answer(); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d after losing the Lease", got)
	}
	if _, err := manager.Get(t.Context(), "acme", "x"); !errors.Is(err, hakoniwa.ErrFenced) {
		t.Errorf("error = %v, want ErrFenced", err)
	}
	if err := <-done; !errors.Is(err, hakoniwa.ErrFenced) {
		t.Errorf("Run = %v, want ErrFenced", err)
	}
	stopRun()
	// The callback that starts to lead may be late.
	if s.startLeading(ctx, manager) {
		t.Error("leads although the Lease is lost")
	}
}

// bucketServer is just enough of S3 to create and read objects.
func bucketServer(t *testing.T) string {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, exists := objects[r.URL.Path]
		switch {
		case r.Method == http.MethodPut && !exists:
			objects[r.URL.Path], _ = io.ReadAll(r.Body)
		case r.Method == http.MethodGet && exists:
			_, _ = w.Write(body)
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		default:
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestServerRefusesBucketOfAnotherInstance(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	c := &config{
		Storage: "s3", S3Bucket: "b", S3Region: "us-east-1", S3Endpoint: bucketServer(t), S3PathStyle: true,
		SandboxNamespace: "sandboxes", SandboxImage: "sandbox", AgentImage: "agent",
	}
	start := func(instance string) error {
		c.InstanceID = instance
		_, err := c.manager(t.Context(), kubefake.NewClientset(), "host")
		return err
	}
	for _, instance := range []string{"first", "first", ""} {
		if err := start(instance); err != nil {
			t.Errorf("instance %q: %v", instance, err)
		}
	}
	if err := start("second"); !errors.Is(err, objstate.ErrWrongInstance) {
		t.Errorf("error = %v, want ErrWrongInstance", err)
	}
}
