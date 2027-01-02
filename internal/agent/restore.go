package agent

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// restore replaces the workspace. The layers are extracted while they are
// downloaded, so a failure leaves the workspace incomplete, and the coordinator
// discards the sandbox.
func (a *Agent) restore(ctx context.Context, req agentapi.RestoreRequest) error {
	if !agentapi.ValidID(req.OpID) {
		return badRequest("op_id is missing or malformed")
	}
	if len(req.Layers) == 0 || req.MaxBytes <= 0 || req.MaxFiles <= 0 {
		return badRequest("there must be layers, and max_bytes and max_files must be positive")
	}
	if err := a.beginRestore(); err != nil {
		return err
	}
	defer a.end()
	if err := a.stopProcesses(ctx); err != nil {
		return err
	}
	a.saved, a.prepared = snapshot{}, snapshot{}
	if err := clearDir(a.config.WorkspaceDir); err != nil {
		return err
	}
	layers := make([]io.Reader, len(req.Layers))
	for i, layer := range req.Layers {
		r := &layerReader{ctx: ctx, agent: a, chunks: layer.Chunks}
		defer r.close()
		layers[i] = r
	}
	index, err := archive.ExtractLayers(ctx, layers, a.config.WorkspaceDir, archive.Options{MaxBytes: req.MaxBytes, MaxFiles: req.MaxFiles})
	if err != nil {
		return archiveError(err)
	}
	a.saved = snapshot{req.OpID, index}
	return nil
}

func (a *Agent) beginRestore() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.begin("restore")
}

// clearDir removes everything in dir but not dir itself, which is a mount.
func clearDir(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	// Entries of read-only directories cannot be removed.
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() || path == dir {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		return root.Chmod(rel, 0o700)
	})
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		errs = append(errs, root.RemoveAll(entry.Name()))
	}
	return errors.Join(errs...)
}
