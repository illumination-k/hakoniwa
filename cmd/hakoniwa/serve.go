package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/httpapi"
	"github.com/illumination-k/hakoniwa/internal/redact"
	"github.com/illumination-k/hakoniwa/objectstore/azureblob"
	"github.com/illumination-k/hakoniwa/objectstore/s3"
	"github.com/illumination-k/hakoniwa/runtime/kube"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

// shutdownTimeout is how long requests may go on after a signal. It is less
// than the 30 s that Kubernetes grants.
const shutdownTimeout = 20 * time.Second

// instanceTimeout limits finding out whose the bucket is.
const instanceTimeout = 30 * time.Second

var errLeaseLost = errors.New("lease lost")

func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: redact.Attr}))
}

// serve runs the server until ctx is canceled, which returns nil, or until it
// must not go on.
func serve(ctx context.Context, c *config) error {
	api, err := httpapi.New(c.APIKeys)
	if err != nil {
		return err
	}
	// The default of 5 requests per second is not enough to watch several Pods
	// start.
	restConfig, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), nil,
	).ClientConfig()
	if err != nil {
		return fmt.Errorf("kubernetes: %w", err)
	}
	restConfig.QPS, restConfig.Burst = 50, 100
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("kubernetes: %w", err)
	}
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	managerConfig, err := c.manager(ctx, client, hostname)
	if err != nil {
		return err
	}
	// Report mistakes now and not only once this is the leader.
	if _, err = hakoniwa.New(managerConfig); err != nil {
		return err
	}
	if c.RuntimeClass == "" {
		slog.Warn("no runtime_class is set: sandboxes are not isolated from the node by a VM")
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.ListenAddr)
	if err != nil {
		return err
	}
	slog.Info("listening", "address", listener.Addr().String())
	s := &server{
		api:      api,
		listener: listener,
		manager:  managerConfig,
		lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Namespace: c.LeaseNamespace, Name: c.LeaseName},
			Client:     client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: managerConfig.Writer},
		},
		leaseDuration: 15 * time.Second,
		renewDeadline: 10 * time.Second,
		retryPeriod:   2 * time.Second,
	}
	return s.run(ctx)
}

func (c *config) manager(ctx context.Context, client kubernetes.Interface, hostname string) (hakoniwa.Config, error) {
	var store interface {
		hakoniwa.ObjectStore
		objstate.Bucket
	}
	var err error
	if c.Storage == "azureblob" {
		store, err = azureblob.New(c.azure())
	} else {
		store, err = s3.New(ctx, c.s3())
	}
	if err != nil {
		return hakoniwa.Config{}, err
	}
	states := objstate.New(store)
	// Before anything else is done with the bucket: with the wrong one, every
	// sandbox would look like garbage.
	instanceCtx, cancel := context.WithTimeout(ctx, instanceTimeout)
	defer cancel()
	instanceID, err := states.Instance(instanceCtx, c.InstanceID)
	if err != nil {
		return hakoniwa.Config{}, err
	}
	slog.Info("bucket belongs to this instance", "instance_id", instanceID)
	kubeConfig, err := c.kube(instanceID)
	if err != nil {
		return hakoniwa.Config{}, err
	}
	runtime, err := kube.New(client, kubeConfig)
	if err != nil {
		return hakoniwa.Config{}, err
	}
	return hakoniwa.Config{
		States:  states,
		Objects: store,
		Runtime: runtime,
		Secret:  []byte(c.PodTokenSecret),
		// Unique, so that a restarted container is not mistaken for the one
		// before, whose last writes may still be on their way.
		Writer:        hostname + "-" + rand.Text()[:8],
		Limits:        c.limits(),
		Shared:        c.shared(),
		SweepInterval: time.Duration(c.SweepIntervalSeconds) * time.Second,

		SnapshotRetention: c.snapshotRetention(),
	}, nil
}

// server serves the API while it holds the Lease.
type server struct {
	api      *httpapi.Server
	listener net.Listener
	manager  hakoniwa.Config
	lock     resourcelock.Interface

	leaseDuration, renewDeadline, retryPeriod time.Duration

	mu      sync.Mutex
	leading *hakoniwa.Manager // nil unless this is the leader
}

// run returns as soon as the Lease is lost, without waiting for anything: the
// process has to end before somebody else gets it.
func (s *server) run(ctx context.Context) error {
	failed := make(chan error, 3) // one for each sender
	httpServer := &http.Server{Handler: s.api.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	defer func() { _ = httpServer.Close() }()
	go func() { failed <- httpServer.Serve(s.listener) }()

	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:          s.lock,
		LeaseDuration: s.leaseDuration,
		RenewDeadline: s.renewDeadline,
		RetryPeriod:   s.retryPeriod,
		// Operations may still be writing when this process ends, so the Lease
		// is left to expire.
		ReleaseOnCancel: false,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				slog.Info("leading")
				// Once the Lease is lost, that is the reason to report.
				if err := s.lead(ctx); err != nil && ctx.Err() == nil {
					failed <- err
				}
			},
			OnStoppedLeading: func() {
				s.stopLeading()
				failed <- errLeaseLost
			},
		},
	})
	if err != nil {
		return err
	}
	// The Lease is kept while requests finish after a signal.
	leaseCtx, stopRenewing := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRenewing()
	go elector.Run(leaseCtx)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		shutdownCtx, cancel := context.WithTimeout(leaseCtx, shutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			slog.Warn("requests were interrupted", "error", err)
		}
	}()
	for {
		select {
		case <-finished:
			return nil
		case err := <-failed:
			if !errors.Is(err, http.ErrServerClosed) { // which is what Shutdown causes
				return err
			}
		}
	}
}

// lead creates the Manager only now, so that it sees everything the previous
// leader wrote.
func (s *server) lead(ctx context.Context) error {
	manager, err := hakoniwa.New(s.manager)
	if err != nil {
		return err
	}
	if !s.startLeading(ctx, manager) {
		return nil
	}
	return manager.Run(ctx)
}

// startLeading does nothing if the Lease is lost already: ctx is canceled
// before stopLeading is called, which may be at the same time.
func (s *server) startLeading(ctx context.Context, manager *hakoniwa.Manager) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	s.leading = manager
	s.api.SetManager(manager)
	return true
}

// stopLeading makes sure that nothing is written any more, even if the process
// takes a while to end.
func (s *server) stopLeading() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.api.SetManager(nil)
	if s.leading != nil {
		s.leading.Stop()
		s.leading = nil
	}
}

func setUpLogging(w io.Writer) {
	logger := newLogger(w)
	slog.SetDefault(logger)
	klog.SetSlogLogger(logger) // client-go
}
