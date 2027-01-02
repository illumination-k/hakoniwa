package workspace

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/illumination-k/hakoniwa/archive"
)

// Restore replaces the contents of the directory with a snapshot, given as all of
// its layers, oldest first. Later ones can refer to it with id.
//
// The layers are extracted while they are downloaded, so a failure leaves the
// directory incomplete.
func (w *Workspace) Restore(ctx context.Context, id string, layers []Layer, limits Limits) error {
	if id == "" || len(layers) == 0 {
		return fail(ErrInvalidArgument, "the snapshot has no ID or no layers")
	}
	if err := limits.check(); err != nil {
		return err
	}
	release, err := w.Use("restore")
	if err != nil {
		return err
	}
	defer release()
	if err = w.quiesce(ctx); err != nil {
		return err
	}
	w.saved, w.prepared = state{}, state{}
	if err = clearDir(w.config.Dir); err != nil {
		return err
	}
	readers := make([]io.Reader, len(layers))
	for i, layer := range layers {
		r := &layerReader{ctx: ctx, chunks: layer.Chunks}
		defer r.close()
		readers[i] = r
	}
	index, err := archive.ExtractLayers(ctx, readers, w.config.Dir, archive.Options{MaxBytes: limits.MaxBytes, MaxFiles: limits.MaxFiles})
	if err != nil {
		return classify(err)
	}
	w.saved = state{id, index}
	return nil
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
