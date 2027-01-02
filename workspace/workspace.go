// Package workspace saves a directory to object storage whenever nobody writes to
// it, and brings it back. Each snapshot only uploads what changed since the one it
// is based on.
//
// It runs next to the directory and needs no storage credentials, only presigned
// requests. What it does not do is to remember snapshots: the caller keeps which
// layers each of them has, and decides which one is the base of the next.
//
// A snapshot consists of layers, oldest first. Those of a new one are the first
// Prepared.Keep layers of its base, and then the one that was uploaded.
package workspace

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/illumination-k/hakoniwa/archive"
)

// Config configures a Workspace. Dir, StagingDir and Quiesce are required.
type Config struct {
	// Dir is what snapshots contain.
	Dir string
	// StagingDir holds a layer until it is uploaded. It must not overlap with Dir.
	StagingDir string
	// Quiesce returns once nothing writes to Dir any more, except for what calls
	// Use, which is refused meanwhile.
	Quiesce func(context.Context) error
	// Patterns select what is left out, as in archive.Options. By default that is
	// nothing, not even secrets.
	Patterns []string
	// ChunkBytes is the size of the parts that layers are uploaded in, as the
	// storage limits that of objects. 0 is 512 MiB.
	ChunkBytes int64
}

// Workspace does one thing at a time: a step of a snapshot, a restore, or nothing
// while somebody uses the directory. What comes in between fails with ErrBusy.
type Workspace struct {
	config Config

	mu sync.Mutex
	// current describes what is in progress; it is empty when idle.
	current string
	// preparing is set while staged is being made.
	preparing bool
	staged    *stagedLayer

	// saved describes the directory as of the snapshot that it was last restored
	// from or saved to, and prepared as of the last Prepare. Whether the caller
	// kept that is only known from the next base. Only the operation in progress
	// uses them, without mu.
	saved, prepared state
}

// state describes the directory at the time of a snapshot.
type state struct {
	id    string
	index *archive.Index
}

// New checks config and returns an idle Workspace.
func New(config Config) (*Workspace, error) {
	if config.Quiesce == nil {
		return nil, errors.New("workspace: Quiesce is not set")
	}
	if config.ChunkBytes < 0 {
		return nil, errors.New("workspace: ChunkBytes is negative")
	}
	config.ChunkBytes = cmp.Or(config.ChunkBytes, 512<<20)
	w := &Workspace{config: config}
	var err error
	if w.config.Dir, err = resolve(config.Dir); err != nil {
		return nil, err
	}
	// Otherwise layers would contain themselves and a restore delete them.
	if w.config.StagingDir, err = w.Outside(config.StagingDir); err != nil {
		return nil, err
	}
	return w, nil
}

// Dir returns Config.Dir without symlinks.
func (w *Workspace) Dir() string { return w.config.Dir }

// Outside returns dir without symlinks. It fails if dir overlaps with the
// workspace.
func (w *Workspace) Outside(dir string) (string, error) {
	resolved, err := resolve(dir)
	if err != nil {
		return "", err
	}
	if contains(w.config.Dir, resolved) || contains(resolved, w.config.Dir) {
		return "", fmt.Errorf("workspace: %s and the workspace %s overlap", resolved, w.config.Dir)
	}
	return resolved, nil
}

func resolve(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("workspace: directory %q is not an absolute path", dir)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("workspace: %w", err)
	}
	return resolved, nil
}

func contains(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// Use reserves the directory for writing until release is called, which must
// happen once. purpose is for the message of ErrBusy. Like every new operation, it
// gives up on a snapshot that is prepared.
func (w *Workspace) Use(purpose string) (release func(), err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.begin(purpose); err != nil {
		return nil, err
	}
	return w.end, nil
}

// Staging tells whether a snapshot is being prepared, or is prepared and neither
// discarded nor given up.
func (w *Workspace) Staging() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.preparing || w.staged != nil
}

// claim reserves the workspace for an operation. The caller must hold w.mu and
// call w.end when done.
func (w *Workspace) claim(operation string) error {
	if w.current != "" {
		return fail(ErrBusy, w.current+" is in progress")
	}
	w.current = operation
	return nil
}

// begin is claim for a new operation. It drops what an earlier Prepare staged:
// starting another operation means that the caller gave up on that, for example
// because it restarted. Refusing instead would block the workspace for good.
func (w *Workspace) begin(operation string) error {
	if err := w.claim(operation); err != nil {
		return err
	}
	w.dropStaged()
	return nil
}

func (w *Workspace) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.current = ""
	w.preparing = false
}

// dropStaged requires w.mu.
func (w *Workspace) dropStaged() {
	if w.staged != nil {
		removeFile(w.staged.path)
		w.staged = nil
	}
}

func (w *Workspace) quiesce(ctx context.Context) error {
	if err := w.config.Quiesce(ctx); err != nil {
		return &failure{ErrNotQuiescent, err}
	}
	return nil
}

func removeFile(path string) {
	if err := os.Remove(path); err != nil {
		slog.Error("remove layer", "error", err)
	}
}
