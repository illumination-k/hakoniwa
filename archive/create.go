package archive

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// deletedEntry is the name of the optional first entry of a layer. Its content is
// the paths that are deleted, each followed by a NUL byte. It is outside of Root,
// so no file of the workspace can have that name.
const deletedEntry = "deleted"

// maxDeleted limits the size of that list, as it is held in memory.
const maxDeleted = 64 << 20

// File is a finished archive on local disk. Whoever receives it removes it.
type File struct {
	Path   string
	SHA256 [sha256.Size]byte
	Size   int64
	// FileCount is the number of entries of the workspace other than directories,
	// unlike what Options.MaxFiles limits. It includes those in other layers.
	FileCount int64
	// Empty means that the workspace has no entries at all.
	Empty bool
}

// Layer is what [CreateLayer] returns.
type Layer struct {
	// File is the new layer, or nil if nothing changed.
	File *File
	// Keep is how many of the layers of base are still needed, from the oldest
	// on. The new one goes on top of them and replaces the others.
	Keep int
	// Index describes the workspace with these layers. It is the base for the
	// next layer, but only once this one is stored: until then, keep the old one.
	Index *Index
}

// Create archives the workspace at dir into a new file in tempDir, which must
// be outside dir. An empty tempDir stands for the default directory for temporary
// files, as with os.CreateTemp. The same tree always yields the same bytes. Nothing may
// write to dir meanwhile. If a limit of opts is exceeded or anything else fails,
// no file is left behind. Bad patterns fail with a PatternError.
func Create(ctx context.Context, dir, tempDir string, opts Options) (*File, error) {
	layer, _, err := createLayer(ctx, dir, tempDir, nil, opts, layersToKeep)
	if err != nil {
		return nil, err
	}
	return layer.File, nil
}

// CreateLayer is like [Create], but archives only what changed since base was
// made, by CreateLayer or [ExtractLayers] for the same dir. Without a base it
// archives everything. Now and then it also includes what older layers have, to
// replace them. See [Layer] for how the result goes together with them.
//
// Changes are found by what the file system tells about each entry, without
// reading it. So a file that was written again with the same content counts as
// changed.
func CreateLayer(ctx context.Context, dir, tempDir string, base *Index, opts Options) (*Layer, error) {
	return createSettledLayer(ctx, dir, tempDir, base, opts, layersToKeep)
}

// mergePolicy is the type of layersToKeep.
type mergePolicy func(changed int64, live, written []int64) int

func createSettledLayer(ctx context.Context, dir, tempDir string, base *Index, opts Options, merge mergePolicy) (*Layer, error) {
	layer, found, err := createLayer(ctx, dir, tempDir, base, opts, merge)
	if err != nil {
		return nil, err
	}
	if err := found.settle(ctx); err != nil {
		if layer.File != nil {
			_ = os.Remove(layer.File.Path)
		}
		return nil, err
	}
	return layer, nil
}

func createLayer(ctx context.Context, dir, tempDir string, base *Index, opts Options, merge mergePolicy) (*Layer, *tree, error) {
	if err := opts.check(); err != nil {
		return nil, nil, err
	}
	if err := checkPatterns(opts.Patterns); err != nil {
		return nil, nil, err
	}
	opts = opts.withDefaults()
	found, err := scan(ctx, dir, opts)
	if err != nil {
		return nil, nil, err
	}

	full := base == nil
	if full {
		base = &Index{}
	}
	changed, deleted := found.compare(base)
	if !changed && !full {
		return &Layer{Keep: len(base.layers), Index: base}, found, nil
	}
	keep := merge(found.costs(base))
	for _, layer := range base.layers[keep:] {
		deleted = append(deleted, layer.deleted...)
	}
	slices.Sort(deleted)
	deleted = slices.Compact(deleted)
	size := 0
	for _, rel := range deleted {
		size += len(rel) + 1
	}
	if size > maxDeleted {
		keep = 0
	}
	if keep == 0 { // there is nothing below to delete from
		deleted = nil
	}
	info := layerInfo{cost: found.assign(keep), deleted: deleted}

	file, err := found.write(ctx, dir, tempDir, keep, deleted, opts)
	if err != nil {
		return nil, nil, err
	}
	layers := append(slices.Clone(base.layers[:keep]), info)
	return &Layer{File: file, Keep: keep, Index: &Index{entries: found.entries, layers: layers}}, found, nil
}

// write archives the entries of the layer with that number.
func (t *tree) write(ctx context.Context, dir, tempDir string, number int, deleted []string, opts Options) (_ *File, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	out, err := os.CreateTemp(tempDir, "hk-archive-*.tar.zst")
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, out.Close())
		if err != nil {
			_ = os.Remove(out.Name())
		}
	}()

	hash := sha256.New()
	frames, err := newFrameWriter(io.MultiWriter(out, hash))
	if err != nil {
		return nil, err
	}
	stream := &limitWriter{w: frames, kind: LimitBytes, limit: opts.MaxBytes}
	w := layerWriter{root: root, prefix: opts.Root + "/", stream: stream, tar: tar.NewWriter(stream)}
	if err = w.addDeleted(deleted); err != nil {
		return nil, err
	}
	for _, rel := range t.order {
		if e := t.entries[rel]; e.layer == number {
			if err = w.add(ctx, rel, e); err != nil {
				return nil, err
			}
		}
	}
	stream.entry = "" // the end of the archive belongs to none
	if err = errors.Join(w.tar.Close(), frames.finish()); err != nil {
		return nil, err
	}
	info, err := out.Stat()
	if err != nil {
		return nil, err
	}
	return &File{Path: out.Name(), SHA256: [sha256.Size]byte(hash.Sum(nil)), Size: info.Size(), FileCount: t.files, Empty: len(t.order) == 0}, nil
}

type layerWriter struct {
	root   *os.Root
	prefix string       // of the names of all entries
	stream *limitWriter // what tar writes to
	tar    *tar.Writer
}

func (w *layerWriter) addDeleted(deleted []string) error {
	if len(deleted) == 0 {
		return nil
	}
	w.stream.entry = deletedEntry
	content := strings.Join(deleted, "\x00") + "\x00"
	header := &tar.Header{Format: tar.FormatPAX, Typeflag: tar.TypeReg, Name: deletedEntry, Mode: 0o600, Size: int64(len(content))}
	if err := w.tar.WriteHeader(header); err != nil {
		return err
	}
	if _, err := io.WriteString(w.tar, content); err != nil {
		return err
	}
	return w.tar.Flush()
}

func (w *layerWriter) add(ctx context.Context, rel string, e *entry) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	name := w.prefix + rel
	w.stream.entry = name
	header := &tar.Header{Format: tar.FormatPAX, Name: name, Mode: e.perm()}
	switch {
	case e.isDir():
		header.Typeflag = tar.TypeDir
		header.Name += "/"
		return w.tar.WriteHeader(header)
	case !e.isFile():
		target, err := w.root.Readlink(rel)
		if err != nil {
			return err
		}
		header.Typeflag = tar.TypeSymlink
		header.Linkname = target
		return w.tar.WriteHeader(header)
	case e.first != rel:
		header.Typeflag = tar.TypeLink
		header.Linkname = w.prefix + e.first
		return w.tar.WriteHeader(header)
	default:
		header.Typeflag = tar.TypeReg
		header.Size = e.size
		header.ModTime = time.Unix(e.modified.Unix())
		return w.addContent(ctx, rel, header, e.signature)
	}
}

func (w *layerWriter) addContent(ctx context.Context, rel string, header *tar.Header, scanned signature) error {
	file, err := w.root.Open(rel)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	opened, err := statWith(func(s *unix.Stat_t) error { return unix.Fstat(int(file.Fd()), s) })
	if err != nil {
		return fmt.Errorf("archive: stat %s: %w", rel, err)
	}
	if opened != scanned {
		return fmt.Errorf("archive: %s changed while being archived", rel)
	}
	if err := w.tar.WriteHeader(header); err != nil {
		return err
	}
	if _, err := io.CopyN(w.tar, contextReader{ctx, file}, header.Size); err != nil {
		return fmt.Errorf("archive: read %s: %w", rel, err)
	}
	// The padding would otherwise be written, and limited, with the next entry.
	return w.tar.Flush()
}
