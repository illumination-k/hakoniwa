package fake

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agent"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// Runtime is a hakoniwa.Runtime whose sandboxes are directories, each with a
// real agent served on a loopback port. Commands run as ordinary processes of
// this machine: there is no isolation at all. Processes that a command leaves
// behind are not stopped either, as only PID 1 can do that.
type Runtime struct {
	// ChunkBytes is that of agent.Config for new sandboxes.
	ChunkBytes int64

	// SharedDir stands for the shared volume, if set. Sandboxes do not see it, but
	// their directories are created.
	SharedDir string

	dir string

	mu        sync.Mutex
	sandboxes map[string]*sandbox
}

var _ hakoniwa.Runtime = (*Runtime)(nil)

// sandbox is also a janitor.
type sandbox struct {
	ref     hakoniwa.SandboxRef
	dir     string
	server  *httptest.Server
	janitor bool
}

// NewRuntime returns a Runtime that keeps its sandboxes below dir. Call Close
// when done.
func NewRuntime(dir string) *Runtime {
	return &Runtime{dir: dir, sandboxes: map[string]*sandbox{}}
}

// Close deletes all sandboxes.
func (r *Runtime) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	errs := make([]error, 0, len(r.sandboxes))
	for name := range r.sandboxes {
		errs = append(errs, r.remove(name))
	}
	return errors.Join(errs...)
}

// CreateSandbox implements hakoniwa.Runtime.
func (r *Runtime) CreateSandbox(ctx context.Context, spec hakoniwa.SandboxSpec) (*hakoniwa.SandboxRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	name := hakoniwa.PodName(spec.SessionKey, spec.Epoch)
	if r.sandboxes[name] != nil {
		return nil, fmt.Errorf("sandbox %s already exists", name)
	}
	uid := rand.Text()
	dir := filepath.Join(r.dir, uid)
	config := agent.Config{
		Credentials:   agentapi.Credentials{Token: spec.Token, SessionKey: spec.SessionKey, Epoch: spec.Epoch},
		WorkspaceDir:  filepath.Join(dir, "workspace"),
		TmpDir:        filepath.Join(dir, "tmp"),
		ArchiveDir:    filepath.Join(dir, "archive"),
		ChunkBytes:    r.ChunkBytes,
		Env:           []string{"PATH=" + os.Getenv("PATH")},
		StopProcesses: func(context.Context) error { return nil },
	}
	for name, value := range spec.Env {
		config.Env = append(config.Env, name+"="+value)
	}
	for _, d := range []string{config.WorkspaceDir, config.TmpDir, config.ArchiveDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	a, err := agent.New(config)
	if err != nil {
		return nil, err
	}
	sharedSubPath := ""
	if r.SharedDir != "" {
		sharedSubPath = hakoniwa.SharedSubPath(spec.SessionKey, spec.Incarnation)
		if err := os.MkdirAll(filepath.Join(r.SharedDir, sharedSubPath), 0o700); err != nil {
			return nil, err
		}
	}
	server := httptest.NewServer(a.Handler())
	s := &sandbox{dir: dir, server: server, ref: hakoniwa.SandboxRef{
		Namespace:  spec.Namespace,
		SessionKey: spec.SessionKey,
		Epoch:      spec.Epoch,
		Name:       name,
		UID:        uid,
		Address:    server.URL,
		CreatedAt:  time.Now().UTC(),

		SharedSubPath: sharedSubPath,
	}}
	r.sandboxes[name] = s
	ref := s.ref
	return &ref, nil
}

// CreateJanitor is for hakoniwa.SharedConfig.
func (r *Runtime) CreateJanitor(ctx context.Context, spec hakoniwa.JanitorSpec) (*hakoniwa.SandboxRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sandboxes[spec.Name] != nil {
		return nil, fmt.Errorf("janitor %s already exists", spec.Name)
	}
	uid := rand.Text()
	dir := filepath.Join(r.dir, uid)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	for _, subPath := range spec.SubPaths { // as the kubelet does
		if err := os.MkdirAll(filepath.Join(r.SharedDir, subPath), 0o700); err != nil {
			return nil, err
		}
	}
	j, err := agent.NewJanitor(agent.JanitorConfig{
		Credentials: agentapi.Credentials{Token: spec.Token, SessionKey: spec.Name, Epoch: spec.Epoch},
		SessionsDir: filepath.Join(r.SharedDir, "sessions"),
		ArchiveDir:  dir,
	})
	if err != nil {
		return nil, err
	}
	server := httptest.NewServer(j.Handler())
	s := &sandbox{dir: dir, server: server, janitor: true, ref: hakoniwa.SandboxRef{
		Namespace: spec.Namespace,
		Epoch:     spec.Epoch,
		Name:      spec.Name,
		UID:       uid,
		Address:   server.URL,
		CreatedAt: time.Now().UTC(),
	}}
	r.sandboxes[spec.Name] = s
	ref := s.ref
	return &ref, nil
}

// DeleteSandbox implements hakoniwa.Runtime.
func (r *Runtime) DeleteSandbox(_ context.Context, ref *hakoniwa.SandboxRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sandboxes[ref.Name]; s == nil || s.ref.UID != ref.UID {
		return nil
	}
	return r.remove(ref.Name)
}

// remove requires r.mu.
func (r *Runtime) remove(name string) error {
	s := r.sandboxes[name]
	delete(r.sandboxes, name)
	// Requests in progress would otherwise delay Close until they are done.
	s.server.CloseClientConnections()
	s.server.Close()
	return os.RemoveAll(s.dir)
}

// ListSandboxes implements hakoniwa.Runtime.
func (r *Runtime) ListSandboxes(context.Context) ([]*hakoniwa.SandboxRef, error) {
	return r.list(false), nil
}

// ListJanitors is for hakoniwa.SharedConfig.
func (r *Runtime) ListJanitors(context.Context) ([]*hakoniwa.SandboxRef, error) {
	return r.list(true), nil
}

func (r *Runtime) list(janitors bool) []*hakoniwa.SandboxRef {
	r.mu.Lock()
	defer r.mu.Unlock()
	refs := make([]*hakoniwa.SandboxRef, 0, len(r.sandboxes))
	for _, s := range r.sandboxes {
		if s.janitor == janitors {
			ref := s.ref
			refs = append(refs, &ref)
		}
	}
	return refs
}

// Workspace returns the workspace directory of a sandbox. Unlike an exec, looking
// there does not count as a possible change.
func (r *Runtime) Workspace(ref *hakoniwa.SandboxRef) string {
	return filepath.Join(r.dir, ref.UID, "workspace")
}

// AgentClient implements hakoniwa.Runtime.
func (r *Runtime) AgentClient(ref *hakoniwa.SandboxRef) (*http.Client, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sandboxes[ref.Name]
	if s == nil || s.ref.UID != ref.UID {
		return nil, "", fmt.Errorf("sandbox %s does not exist", ref.Name)
	}
	return s.server.Client(), s.server.URL, nil
}
