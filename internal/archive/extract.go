package archive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
// anyone else. maxBytes limits the uncompressed size (ErrTooLarge). Archives
// that Create would not produce fail with ErrInvalid. On failure dir is left
// partially filled.
//
// Symlinks are recreated as they were, including those pointing outside the
// workspace (as in Python virtual environments), but nothing is ever written
// through one: every entry must lie in a directory created by the archive.
func Extract(ctx context.Context, r io.Reader, dir string, maxBytes int64) error {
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
	stream := &limitReader{r: decompressor, left: maxBytes}

	x := extractor{
		root:     root,
		tar:      tar.NewReader(stream),
		left:     maxBytes,
		dirModes: map[string]fs.FileMode{".": 0},
		files:    map[string]struct{}{},
	}
	for {
		header, err := x.tar.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return readError(ctx, err)
		}
		if err := x.extract(ctx, header); err != nil {
			return err
		}
	}
	// Reading to the end is what verifies the last zstd checksum.
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return readError(ctx, err)
	}
	if stream.left == maxBytes {
		return fmt.Errorf("%w: empty", ErrInvalid)
	}
	return x.applyDirModes()
}

type extractor struct {
	root *os.Root
	tar  *tar.Reader
	// left is the remaining allowance for file contents. The stream limit
	// alone would miss sparse files, which expand to more than they occupy.
	left     int64
	dirs     []string // in creation order
	dirModes map[string]fs.FileMode
	files    map[string]struct{}
}

func (x *extractor) extract(ctx context.Context, header *tar.Header) error {
	name := header.Name
	if header.Typeflag == tar.TypeDir {
		name = strings.TrimSuffix(name, "/")
	}
	rel, err := entryPath(name)
	if err != nil {
		return err
	}
	// This also rejects parents that are symlinks.
	if _, ok := x.dirModes[path.Dir(rel)]; !ok {
		return fmt.Errorf("%w: the parent of %q is not a directory in the archive", ErrInvalid, name)
	}
	mode := fs.FileMode(header.Mode & 0o777) //nolint:gosec // masked to nine bits
	switch header.Typeflag {
	case tar.TypeDir:
		// Writable for now; applyDirModes sets the real mode at the end.
		if err := x.root.Mkdir(rel, 0o700); err != nil {
			return createError(err)
		}
		x.dirs = append(x.dirs, rel)
		x.dirModes[rel] = mode
		return nil
	case tar.TypeSymlink:
		if header.Linkname == "" {
			return fmt.Errorf("%w: symlink %q has no target", ErrInvalid, name)
		}
		return createError(x.root.Symlink(header.Linkname, rel))
	case tar.TypeLink:
		target, err := entryPath(header.Linkname)
		if err != nil {
			return err
		}
		if _, ok := x.files[target]; !ok {
			return fmt.Errorf("%w: hard link %q to %q, which is not an earlier file", ErrInvalid, name, header.Linkname)
		}
		x.files[rel] = struct{}{}
		return createError(x.root.Link(target, rel))
	case tar.TypeReg:
		x.files[rel] = struct{}{}
		return x.extractFile(ctx, rel, mode, header)
	default:
		return fmt.Errorf("%w: entry %q has unsupported type %q", ErrInvalid, name, header.Typeflag)
	}
}

func (x *extractor) extractFile(ctx context.Context, rel string, mode fs.FileMode, header *tar.Header) (err error) {
	if x.left -= header.Size; x.left < 0 {
		return ErrTooLarge
	}
	file, err := x.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return createError(err)
	}
	if _, err := io.Copy(file, contextReader{ctx, tarContent{x.tar}}); err != nil {
		_ = file.Close()
		if contentErr, ok := errors.AsType[*contentError](err); ok {
			return readError(ctx, contentErr.err)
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

// readError classifies a failure to read the archive.
func readError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrTooLarge) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrInvalid, err)
}

// createError classifies a failure to create an entry. As the destination was
// empty, an existing path means that the archive has it twice.
func createError(err error) error {
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return err
}
