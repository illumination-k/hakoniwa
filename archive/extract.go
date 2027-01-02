package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// maxWindow bounds the memory an archive can make the decompressor use. It is
// well above what Create needs.
const maxWindow = 64 << 20

// Files up to maxBuffered bytes are written by several goroutines at a time, as
// creating them takes longer than reading them from the archive.
const (
	maxBuffered = 1 << 20
	maxWriters  = 8
)

// Extract unpacks an archive of [Create] into dir, which must be empty and not in
// use by anyone else. The limits of opts are enforced while reading, whatever the
// archive claims. Archives that Create would not produce fail with an
// InvalidError. On failure dir is left partially filled.
//
// Symlinks are recreated as they were, including those pointing outside the
// workspace (as in Python virtual environments), but nothing is ever written
// through one: every entry must lie in a directory created by the archive.
func Extract(ctx context.Context, r io.Reader, dir string, opts Options) error {
	_, err := extract(ctx, []io.Reader{r}, dir, opts)
	return err
}

// ExtractLayers is like [Extract], but for the layers of [CreateLayer], given from
// the oldest to the newest. It reads them one after the other, beginning with the
// newest. The index is the base for the next layer.
func ExtractLayers(ctx context.Context, layers []io.Reader, dir string, opts Options) (*Index, error) {
	x, err := extract(ctx, layers, dir, opts)
	if err != nil {
		return nil, err
	}
	found, err := scan(ctx, dir, Options{}.withDefaults())
	if err != nil {
		return nil, err
	}
	index, err := x.index(found)
	if err != nil {
		return nil, err
	}
	if err := found.settle(ctx); err != nil {
		return nil, err
	}
	return index, nil
}

func extract(ctx context.Context, layers []io.Reader, dir string, opts Options) (*extractor, error) {
	if err := opts.check(); err != nil {
		return nil, err
	}
	if len(layers) == 0 {
		return nil, &InvalidError{Msg: "no layers"}
	}
	opts = opts.withDefaults()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	x := newExtractor(root, opts, len(layers))
	// From the newest on, so that every path is created only once, in its final
	// state, and nothing is overwritten or deleted.
	for number, r := range slices.Backward(layers) {
		if err := x.extractLayer(ctx, r, number); err != nil {
			return nil, err
		}
	}
	return x, x.applyDirModes()
}

func newExtractor(root *os.Root, opts Options, layers int) *extractor {
	return &extractor{
		root:    root,
		opts:    opts,
		left:    opts.MaxBytes,
		created: map[string]int{},
		isDir:   map[string]bool{},
		deleted: map[string]struct{}{},
		oldest:  map[string]int{},
		layers:  make([]layerInfo, layers),
	}
}

type extractor struct {
	root *os.Root
	opts Options
	// left is the remaining allowance for file contents. The stream limit
	// alone would miss sparse files, which expand to more than they occupy.
	left int64

	created map[string]int // the layer that each path is from
	isDir   map[string]bool
	dirs    []createdDir // in creation order
	// deleted are the paths that newer layers hide in the current one.
	deleted map[string]struct{}
	// oldest is the oldest layer so far with each path that newer layers have or
	// delete too.
	oldest map[string]int
	layers []layerInfo
}

// index describes what was extracted, as found on disk.
func (x *extractor) index(found *tree) (*Index, error) {
	for rel, e := range found.entries {
		layer, ok := x.created[rel]
		if !ok {
			return nil, fmt.Errorf("archive: %s was created while extracting", rel)
		}
		e.layer, e.oldest = layer, layer
		if oldest, ok := x.oldest[rel]; ok {
			e.oldest = oldest
		}
	}
	for _, layer := range x.layers {
		for rel := range layer.deleted {
			if oldest, ok := x.oldest[rel]; ok {
				layer.deleted[rel] = oldest
			}
		}
	}
	return &Index{entries: found.entries, layers: x.layers}, nil
}

type createdDir struct {
	rel  string
	mode fs.FileMode
}

// layerExtractor is for a single layer.
type layerExtractor struct {
	*extractor
	tar    *tar.Reader
	number int
	// visible has the directories of this layer. Those set to false are hidden by
	// newer layers, with everything in them.
	visible map[string]bool
	files   map[string]struct{} // created from this layer, without links
	links   []*tar.Header
	writers writers
}

func (x *extractor) newLayer(number int) *layerExtractor {
	return &layerExtractor{
		extractor: x,
		number:    number,
		visible:   map[string]bool{".": true},
		files:     map[string]struct{}{},
	}
}

func (x *extractor) extractLayer(ctx context.Context, r io.Reader, number int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := x.newLayer(number)
	l.writers = writers{slots: make(chan struct{}, maxWriters), cancel: cancel}
	err := l.read(ctx, r)
	// A failed writer is also why reading was canceled.
	if failure := l.writers.wait(); failure != nil {
		return failure
	}
	if err != nil {
		return err
	}
	// Only now do all files exist. Nothing else depends on links.
	for _, header := range l.links {
		if err := x.root.Link(strings.TrimPrefix(header.Linkname, x.opts.Root+"/"), strings.TrimPrefix(header.Name, x.opts.Root+"/")); err != nil {
			return createError(header.Name, err)
		}
	}
	l.hideDeleted()
	return nil
}

// hideDeleted is for after the layer, as its list only concerns older ones.
func (l *layerExtractor) hideDeleted() {
	for rel := range l.layers[l.number].deleted {
		l.deleted[rel] = struct{}{}
	}
}

func (l *layerExtractor) read(ctx context.Context, r io.Reader) error {
	decompressor, err := zstd.NewReader(contextReader{ctx, r}, zstd.WithDecoderMaxWindow(maxWindow))
	if err != nil {
		return err
	}
	defer decompressor.Close()
	stream := &limitReader{r: decompressor, kind: LimitBytes, limit: l.opts.MaxBytes}
	l.tar = tar.NewReader(stream)
	var end int64 // of the last entry in the stream
	for first := true; ; first = false {
		header, err := l.tar.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return readError(ctx, "", err)
		}
		const block = 512
		end = stream.read + (header.Size+block-1)/block*block
		if header.Typeflag == tar.TypeDir {
			header.Name = strings.TrimSuffix(header.Name, "/")
		}
		stream.entry = header.Name
		if first && header.Name == deletedEntry {
			err = l.readDeleted(ctx, header)
		} else {
			err = l.extract(ctx, header)
		}
		if err != nil {
			return err
		}
		stream.entry = "" // what follows may belong to this entry or the next
	}
	marked := stream.read-end >= 1024
	// Reading to the end is what verifies the last zstd checksum.
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return readError(ctx, "", err)
	}
	if stream.read == 0 {
		return &InvalidError{Msg: "empty"}
	}
	// The tar reader also accepts a stream that just stops, as it does if whole
	// zstd frames are missing.
	if !marked {
		return &InvalidError{Msg: "the end is missing", Err: io.ErrUnexpectedEOF}
	}
	return nil
}

func (l *layerExtractor) readDeleted(ctx context.Context, header *tar.Header) error {
	invalid := func(msg string) error {
		return &InvalidError{Entry: header.Name, Msg: msg}
	}
	if l.number == 0 {
		return invalid("there is no older layer to delete from")
	}
	if header.Typeflag != tar.TypeReg || header.Size > maxDeleted {
		return invalid("not a list of paths")
	}
	content, err := io.ReadAll(l.tar)
	if err != nil {
		return readError(ctx, header.Name, err)
	}
	list, ok := strings.CutSuffix(string(content), "\x00")
	if !ok {
		return invalid("not a list of paths")
	}
	deleted := map[string]int{}
	for rel := range strings.SplitSeq(list, "\x00") {
		if _, ok := entryPath(l.opts.Root, l.opts.Root+"/"+rel); !ok {
			return invalid(fmt.Sprintf("%q is not a clean path", rel))
		}
		deleted[rel] = l.number // index knows better if an older layer has it
	}
	l.layers[l.number].deleted = deleted
	return nil
}

func (l *layerExtractor) extract(ctx context.Context, header *tar.Header) error {
	rel, create, err := l.admit(header)
	if err != nil || !create {
		return err
	}
	mode := fs.FileMode(header.Mode & 0o777) //nolint:gosec // masked to nine bits
	switch header.Typeflag {
	case tar.TypeDir:
		// Writable for now; applyDirModes sets the real mode at the end.
		if err := l.root.Mkdir(rel, 0o700); err != nil {
			return createError(header.Name, err)
		}
		l.dirs = append(l.dirs, createdDir{rel, mode})
		return nil
	case tar.TypeSymlink:
		return createError(header.Name, l.root.Symlink(header.Linkname, rel))
	case tar.TypeLink:
		l.links = append(l.links, header)
		return nil
	default: // validate leaves only regular files
		return l.extractFile(ctx, rel, mode, header)
	}
}

// admit decides whether to create an entry, and takes note of it. It does not touch
// the file system.
func (l *layerExtractor) admit(header *tar.Header) (rel string, create bool, err error) {
	// Before any limit, so that an invalid archive is reported as such.
	rel, visible, err := l.validate(header)
	if err != nil {
		return "", false, err
	}
	l.layers[l.number].cost += entryCost + header.Size
	if header.Typeflag == tar.TypeDir {
		l.visible[rel] = visible
	}
	_, created := l.created[rel]
	if _, deleted := l.deleted[rel]; created || deleted {
		l.oldest[rel] = l.number
	}
	if !visible || created { // a directory can be visible and in a newer layer too
		return rel, false, nil
	}
	if count := int64(len(l.created)) + 1; count > l.opts.MaxFiles {
		return "", false, &LimitError{Kind: LimitFiles, Limit: l.opts.MaxFiles, Actual: count, Entry: header.Name}
	}
	l.created[rel] = l.number
	switch header.Typeflag {
	case tar.TypeDir:
		l.isDir[rel] = true
	case tar.TypeReg:
		l.files[rel] = struct{}{}
	}
	return rel, true, nil
}

// validate checks the structure of an entry. It returns its path relative to the
// workspace and whether newer layers leave it visible.
func (l *layerExtractor) validate(header *tar.Header) (rel string, visible bool, err error) {
	invalid := func(format string, args ...any) (string, bool, error) {
		return "", false, &InvalidError{Entry: header.Name, Msg: fmt.Sprintf(format, args...)}
	}
	rel, ok := entryPath(l.opts.Root, header.Name)
	if !ok {
		return invalid("the entry name is not a clean path below %q", l.opts.Root)
	}
	// This also rejects parents that are symlinks.
	visible, ok = l.visible[path.Dir(rel)]
	if !ok {
		return invalid("the parent is not a directory in the archive")
	}
	if _, ok := l.deleted[rel]; ok {
		visible = false
	}
	if number, ok := l.created[rel]; ok {
		if number == l.number {
			return "", false, &InvalidError{Entry: header.Name, Msg: "the path exists already", Err: fs.ErrExist}
		}
		// Only the contents of directories are combined.
		visible = visible && header.Typeflag == tar.TypeDir && l.isDir[rel]
	}
	switch header.Typeflag {
	case tar.TypeDir, tar.TypeReg:
	case tar.TypeSymlink:
		if header.Linkname == "" {
			return invalid("the symlink has no target")
		}
	case tar.TypeLink:
		target, ok := entryPath(l.opts.Root, header.Linkname)
		if ok && visible {
			_, ok = l.files[target]
		}
		if !ok {
			return invalid("hard link to %q, which is not an earlier file", header.Linkname)
		}
	default:
		return invalid("unsupported type %q", header.Typeflag)
	}
	return rel, visible, nil
}

func (l *layerExtractor) extractFile(ctx context.Context, rel string, mode fs.FileMode, header *tar.Header) error {
	if header.Size > l.opts.MaxSingleFile {
		return &LimitError{Kind: LimitSingleFile, Limit: l.opts.MaxSingleFile, Actual: header.Size, Entry: header.Name}
	}
	if header.Size > l.left {
		actual := l.opts.MaxBytes - l.left + header.Size
		if actual < 0 { // overflow, as the archive may claim any size
			actual = math.MaxInt64
		}
		return &LimitError{Kind: LimitBytes, Limit: l.opts.MaxBytes, Actual: actual, Entry: header.Name}
	}
	l.left -= header.Size
	// The header may lie, so what is really copied counts too.
	content := &limitReader{r: contextReader{ctx, tarContent{l.tar}}, kind: LimitSingleFile, limit: l.opts.MaxSingleFile, entry: header.Name}
	if header.Size > maxBuffered {
		return contentErrorOf(ctx, header.Name, l.writeFile(rel, mode, header, content))
	}
	buffer := bytes.NewBuffer(make([]byte, 0, header.Size+bytes.MinRead))
	if _, err := buffer.ReadFrom(content); err != nil {
		return contentErrorOf(ctx, header.Name, err)
	}
	l.writers.run(func() error { return l.writeFile(rel, mode, header, buffer) })
	return nil
}

func (x *extractor) writeFile(rel string, mode fs.FileMode, header *tar.Header, content io.Reader) error {
	file, err := x.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return createError(header.Name, err)
	}
	if _, err := io.Copy(file, content); err != nil {
		_ = file.Close()
		return err
	}
	if err := errors.Join(file.Chmod(mode), file.Close()); err != nil {
		return err
	}
	// A zero access time leaves it unchanged.
	return x.root.Chtimes(rel, time.Time{}, header.ModTime)
}

// applyDirModes goes children first, as a parent may become inaccessible.
func (x *extractor) applyDirModes() error {
	for _, dir := range slices.Backward(x.dirs) {
		if err := x.root.Chmod(dir.rel, dir.mode); err != nil {
			return err
		}
	}
	return nil
}

// writers runs a limited number of functions at a time. The first failure cancels
// the rest of the work.
type writers struct {
	slots  chan struct{}
	group  sync.WaitGroup
	once   sync.Once
	err    error
	cancel context.CancelFunc
}

func (w *writers) run(f func() error) {
	w.slots <- struct{}{}
	w.group.Go(func() {
		defer func() { <-w.slots }()
		if err := f(); err != nil {
			w.once.Do(func() {
				w.err = err
				w.cancel()
			})
		}
	})
}

func (w *writers) wait() error {
	w.group.Wait()
	return w.err
}

// tarContent marks read errors, to tell a damaged archive from a full disk.
type tarContent struct{ r io.Reader }

type contentError struct{ err error }

func (e *contentError) Error() string { return e.err.Error() }

func (t tarContent) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = &contentError{err}
	}
	return n, err
}

// contentErrorOf classifies a failure to copy from tarContent.
func contentErrorOf(ctx context.Context, entry string, err error) error {
	if contentErr, ok := errors.AsType[*contentError](err); ok {
		return readError(ctx, entry, contentErr.err)
	}
	return err
}

// readError classifies a failure to read the archive. The entry is empty if the
// failure is not in the content of one.
func readError(ctx context.Context, entry string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrTooLarge) {
		return err
	}
	return &InvalidError{Entry: entry, Msg: "cannot read the archive", Err: err}
}

// createError classifies a failure to create an entry. As the destination was
// empty, an existing path means that the file system takes two names for the same.
func createError(entry string, err error) error {
	if errors.Is(err, fs.ErrExist) {
		return &InvalidError{Entry: entry, Msg: "the path exists already", Err: err}
	}
	return err
}
