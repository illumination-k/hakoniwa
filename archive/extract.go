package archive

import (
	"archive/tar"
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
	"time"

	"github.com/klauspost/compress/zstd"
)

// maxWindow bounds the memory an archive can make the decompressor use. It is
// well above what Create needs.
const maxWindow = 64 << 20

// Extract unpacks an archive into dir, which must be empty and not in use by
// anyone else. The limits of opts are enforced while reading, whatever the
// archive claims. Archives that Create would not produce fail with an
// InvalidError. On failure dir is left partially filled.
//
// Symlinks are recreated as they were, including those pointing outside the
// workspace (as in Python virtual environments), but nothing is ever written
// through one: every entry must lie in a directory created by the archive.
func Extract(ctx context.Context, r io.Reader, dir string, opts Options) error {
	if err := opts.checkLimits(); err != nil {
		return err
	}
	opts = opts.withDefaults()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	decompressor, err := zstd.NewReader(contextReader{ctx, r}, zstd.WithDecoderMaxWindow(maxWindow))
	if err != nil {
		return err
	}
	defer decompressor.Close()
	stream := &limitReader{r: decompressor, kind: LimitBytes, limit: opts.MaxBytes}

	x := extractor{
		root:     root,
		tar:      tar.NewReader(stream),
		opts:     opts,
		left:     opts.MaxBytes,
		dirModes: map[string]fs.FileMode{".": 0},
		files:    map[string]struct{}{},
	}
	for {
		header, err := x.tar.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return readError(ctx, "", err)
		}
		if header.Typeflag == tar.TypeDir {
			header.Name = strings.TrimSuffix(header.Name, "/")
		}
		stream.entry = header.Name
		if err := x.extract(ctx, header); err != nil {
			return err
		}
		stream.entry = "" // what follows may belong to this entry or the next
	}
	// Reading to the end is what verifies the last zstd checksum.
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return readError(ctx, "", err)
	}
	if stream.read == 0 {
		return &InvalidError{Msg: "empty"}
	}
	return x.applyDirModes()
}

type extractor struct {
	root *os.Root
	tar  *tar.Reader
	opts Options
	// left is the remaining allowance for file contents. The stream limit
	// alone would miss sparse files, which expand to more than they occupy.
	left     int64
	count    int64    // all entries, including directories
	dirs     []string // in creation order
	dirModes map[string]fs.FileMode
	files    map[string]struct{}
}

func (x *extractor) extract(ctx context.Context, header *tar.Header) error {
	// Before any limit, so that an invalid archive is reported as such.
	rel, err := x.validate(header)
	if err != nil {
		return err
	}
	if x.count++; x.count > x.opts.MaxFiles {
		return &LimitError{Kind: LimitFiles, Limit: x.opts.MaxFiles, Actual: x.count, Entry: header.Name}
	}
	mode := fs.FileMode(header.Mode & 0o777) //nolint:gosec // masked to nine bits
	switch header.Typeflag {
	case tar.TypeDir:
		// Writable for now; applyDirModes sets the real mode at the end.
		if err := x.root.Mkdir(rel, 0o700); err != nil {
			return createError(header.Name, err)
		}
		x.dirs = append(x.dirs, rel)
		x.dirModes[rel] = mode
		return nil
	case tar.TypeSymlink:
		return createError(header.Name, x.root.Symlink(header.Linkname, rel))
	case tar.TypeLink:
		x.files[rel] = struct{}{}
		return createError(header.Name, x.root.Link(strings.TrimPrefix(header.Linkname, Root+"/"), rel))
	default: // validate leaves only regular files
		x.files[rel] = struct{}{}
		return x.extractFile(ctx, rel, mode, header)
	}
}

// validate checks the structure of an entry and returns its path relative to
// the workspace.
func (x *extractor) validate(header *tar.Header) (string, error) {
	invalid := func(format string, args ...any) (string, error) {
		return "", &InvalidError{Entry: header.Name, Msg: fmt.Sprintf(format, args...)}
	}
	rel, ok := entryPath(header.Name)
	if !ok {
		return invalid("the entry name is not a clean path below %q", Root)
	}
	// This also rejects parents that are symlinks.
	if _, ok := x.dirModes[path.Dir(rel)]; !ok {
		return invalid("the parent is not a directory in the archive")
	}
	switch header.Typeflag {
	case tar.TypeDir, tar.TypeReg:
	case tar.TypeSymlink:
		if header.Linkname == "" {
			return invalid("the symlink has no target")
		}
	case tar.TypeLink:
		target, ok := entryPath(header.Linkname)
		if ok {
			_, ok = x.files[target]
		}
		if !ok {
			return invalid("hard link to %q, which is not an earlier file", header.Linkname)
		}
	default:
		return invalid("unsupported type %q", header.Typeflag)
	}
	return rel, nil
}

func (x *extractor) extractFile(ctx context.Context, rel string, mode fs.FileMode, header *tar.Header) (err error) {
	if header.Size > x.opts.MaxSingleFile {
		return &LimitError{Kind: LimitSingleFile, Limit: x.opts.MaxSingleFile, Actual: header.Size, Entry: header.Name}
	}
	if header.Size > x.left {
		actual := x.opts.MaxBytes - x.left + header.Size
		if actual < 0 { // overflow, as the archive may claim any size
			actual = math.MaxInt64
		}
		return &LimitError{Kind: LimitBytes, Limit: x.opts.MaxBytes, Actual: actual, Entry: header.Name}
	}
	x.left -= header.Size
	file, err := x.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return createError(header.Name, err)
	}
	// The header may lie, so what is really copied counts too.
	content := &limitReader{r: contextReader{ctx, tarContent{x.tar}}, kind: LimitSingleFile, limit: x.opts.MaxSingleFile, entry: header.Name}
	if _, err := io.Copy(file, content); err != nil {
		_ = file.Close()
		if contentErr, ok := errors.AsType[*contentError](err); ok {
			return readError(ctx, header.Name, contentErr.err)
		}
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
		if err := x.root.Chmod(dir, x.dirModes[dir]); err != nil {
			return err
		}
	}
	return nil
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
// empty, an existing path means that the archive has it twice.
func createError(entry string, err error) error {
	if errors.Is(err, fs.ErrExist) {
		return &InvalidError{Entry: entry, Msg: "the path exists already", Err: err}
	}
	return err
}
