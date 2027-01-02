package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// restore replaces the workspace. Nothing is touched until the archive is
// known to be the announced one; a failure after that leaves the workspace
// incomplete, and the coordinator discards the sandbox.
func (a *Agent) restore(ctx context.Context, req agentapi.RestoreRequest) error {
	sum, err := hex.DecodeString(req.SHA256)
	if err != nil || len(sum) != sha256.Size {
		return badRequest("sha256 is malformed")
	}
	if req.Bytes <= 0 || req.MaxBytes <= 0 || req.MaxFiles <= 0 {
		return badRequest("bytes, max_bytes and max_files must be positive")
	}
	if err = a.beginRestore(); err != nil {
		return err
	}
	defer a.end()

	file, err := os.CreateTemp(a.config.ArchiveDir, "hk-restore-*.tar.zst")
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
		removeFile(file.Name())
	}()
	if err := a.download(ctx, file, req.URL, [sha256.Size]byte(sum), req.Bytes); err != nil {
		return err
	}
	if _, err := file.Seek(0, 0); err != nil {
		return err
	}
	if err := a.stopProcesses(ctx); err != nil {
		return err
	}
	if err := clearDir(a.config.WorkspaceDir); err != nil {
		return err
	}
	a.stale = false
	if err := archive.Extract(ctx, file, a.config.WorkspaceDir, archive.Options{MaxBytes: req.MaxBytes, MaxFiles: req.MaxFiles}); err != nil {
		return archiveError(err)
	}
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
