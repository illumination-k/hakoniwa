package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"

	"github.com/illumination-k/hakoniwa/archive"
)

// Limits bound a snapshot. Both are required.
type Limits struct {
	// MaxBytes limits each uncompressed layer and the size of all files.
	MaxBytes int64
	// MaxFiles limits all entries, including directories.
	MaxFiles int64
}

func (l Limits) check() error {
	if l.MaxBytes <= 0 || l.MaxFiles <= 0 {
		return fail(ErrInvalidArgument, "the limits of bytes and files must be positive")
	}
	return nil
}

// Chunk identifies a part of a layer.
type Chunk struct {
	// SHA256 is lowercase hex.
	SHA256 string
	Bytes  int64
}

// Prepared describes the layer that is ready to be uploaded.
type Prepared struct {
	// Unchanged means that there is none, as nothing changed since the base.
	Unchanged bool
	// Keep is how many layers of the base are still needed, from the oldest on.
	// The new one goes on top of them.
	Keep int
	// Chunks are the parts that the new layer is to be uploaded in.
	Chunks []Chunk
	// FileCount is that of the whole workspace, without directories.
	FileCount int64
}

// stagedLayer is a prepared snapshot.
type stagedLayer struct {
	id       string
	path     string
	prepared *Prepared
	uploaded int // the number of chunks
}

// Prepare archives what changed since the snapshot base, which is empty for the
// empty directory. If it is not known how the directory looked then, everything is
// archived. Repeating it with the same id returns the layer that is already there.
//
// The layer is kept until Discard or another operation. An id is never used for
// two snapshots, as later ones refer to it as their base.
func (w *Workspace) Prepare(ctx context.Context, id, base string, limits Limits) (*Prepared, error) {
	if id == "" {
		return nil, fail(ErrInvalidArgument, "the snapshot has no ID")
	}
	if err := limits.check(); err != nil {
		return nil, err
	}
	if prepared, err := w.beginPrepare(id); prepared != nil || err != nil {
		return prepared, err
	}
	defer w.end()
	if err := w.quiesce(ctx); err != nil {
		return nil, err
	}
	layer, err := archive.CreateLayer(ctx, w.config.Dir, w.config.StagingDir, w.indexOf(base), archive.Options{
		MaxBytes: limits.MaxBytes,
		MaxFiles: limits.MaxFiles,
		Patterns: w.config.Patterns,
	})
	if err != nil {
		return nil, classify(err)
	}
	if layer.File == nil {
		return &Prepared{Unchanged: true}, nil
	}
	if layer.File.Empty && base == "" {
		removeFile(layer.File.Path)
		return &Prepared{Unchanged: true}, nil
	}
	chunks, err := split(layer.File, w.config.ChunkBytes)
	if err != nil {
		removeFile(layer.File.Path)
		return nil, err
	}
	w.prepared = state{id, layer.Index}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.staged = &stagedLayer{id: id, path: layer.File.Path, prepared: &Prepared{
		Keep:      layer.Keep,
		Chunks:    chunks,
		FileCount: layer.File.FileCount,
	}}
	return w.staged.prepared, nil
}

// indexOf returns the index of the base, or nil if it is not known. What the
// caller considers the base tells whether it kept the last prepared snapshot, even
// if it restarted since.
func (w *Workspace) indexOf(base string) *archive.Index {
	if w.prepared.id == base {
		w.saved = w.prepared
	}
	w.prepared = state{}
	if w.saved.id != base {
		w.saved = state{}
	}
	return w.saved.index
}

// beginPrepare returns the layer if the snapshot is already prepared.
func (w *Workspace) beginPrepare(id string) (*Prepared, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.staged != nil && w.staged.id == id {
		return w.staged.prepared, nil
	}
	if err := w.begin(snapshotOperation(id)); err != nil {
		return nil, err
	}
	w.preparing = true
	return nil, nil
}

// split describes the chunks of an archive, all of the given size but the last.
func split(archived *archive.File, size int64) ([]Chunk, error) {
	file, err := os.Open(archived.Path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	var chunks []Chunk
	for left := archived.Size; left > 0; left -= size {
		hash := sha256.New()
		n, err := io.CopyN(hash, file, min(left, size))
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, Chunk{SHA256: hex.EncodeToString(hash.Sum(nil)), Bytes: n})
	}
	return chunks, nil
}

func snapshotOperation(id string) string { return "checkpoint " + id }

// Upload sends a prepared layer to the storage, with one target for each of its
// chunks, in order. After a failure it can be repeated, and goes on with what is
// missing.
func (w *Workspace) Upload(ctx context.Context, id string, targets []Target) error {
	staged, err := w.beginUpload(id)
	if err != nil {
		return err
	}
	defer w.end()
	chunks := staged.prepared.Chunks
	if len(targets) != len(chunks) {
		return fail(ErrInvalidArgument, fmt.Sprintf("there are %d chunks, not %d", len(chunks), len(targets)))
	}
	file, err := os.Open(staged.path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	// What an earlier call stored is not sent again: the storage may refuse to
	// overwrite it.
	for i := staged.uploaded; i < len(chunks); i++ {
		part := io.NewSectionReader(file, int64(i)*w.config.ChunkBytes, chunks[i].Bytes)
		if err := Put(ctx, part, targets[i]); err != nil {
			return err
		}
		staged.uploaded++
	}
	return nil
}

// beginUpload claims the workspace. Nothing else uses the staged layer until it is
// released.
func (w *Workspace) beginUpload(id string) (*stagedLayer, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.staged == nil || w.staged.id != id {
		return nil, ErrNotPrepared
	}
	return w.staged, w.claim(snapshotOperation(id))
}

// Discard deletes a prepared layer, uploaded or not. It succeeds if there is none.
func (w *Workspace) Discard(id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.current == snapshotOperation(id) {
		return fail(ErrBusy, w.current+" is in progress")
	}
	if w.staged != nil && w.staged.id == id {
		w.dropStaged()
	}
	return nil
}
