package archive

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/klauspost/compress/zstd"
)

// File is a finished archive on local disk. Whoever receives it removes it.
type File struct {
	Path   string
	SHA256 [sha256.Size]byte
	Size   int64
	// FileCount is the number of entries other than directories.
	FileCount int64
	// Empty means that there are no entries at all.
	Empty bool
}

// Create archives the workspace at dir into a new file in tempDir, which must
// be outside dir. The same tree always yields the same bytes. Nothing may
// write to dir meanwhile. maxBytes limits the uncompressed size (ErrTooLarge).
func Create(ctx context.Context, dir, tempDir string, maxBytes int64) (_ *File, err error) {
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
	// One goroutine, so that the output does not depend on the machine.
	compressor, err := zstd.NewWriter(io.MultiWriter(out, hash), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer func() { _ = compressor.Close() }() // closing twice is harmless
	c := creator{
		tar:   tar.NewWriter(&limitWriter{w: compressor, left: maxBytes}),
		links: map[inode]string{},
	}
	if err = c.addTree(ctx, dir); err != nil {
		return nil, err
	}
	if err = errors.Join(c.tar.Close(), compressor.Close()); err != nil {
		return nil, err
	}
	info, err := out.Stat()
	if err != nil {
		return nil, err
	}
	return &File{Path: out.Name(), SHA256: [sha256.Size]byte(hash.Sum(nil)), Size: info.Size(), FileCount: c.files, Empty: c.files == 0 && c.dirs == 0}, nil
}

type inode struct{ dev, ino uint64 }

type creator struct {
	tar   *tar.Writer
	links map[inode]string // entry names of files that have several links
	files int64
	dirs  int64
}

func (c *creator) addTree(ctx context.Context, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	// WalkDir visits each directory in lexical order, parents first, and does
	// not follow symlinks.
	return filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if excluded(rel) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return c.add(ctx, root, rel, info)
	})
}

func (c *creator) add(ctx context.Context, root *os.Root, rel string, info fs.FileInfo) error {
	header := &tar.Header{
		Format: tar.FormatPAX,
		Name:   Root + "/" + rel,
		Mode:   int64(info.Mode().Perm()),
	}
	switch info.Mode().Type() {
	case fs.ModeDir:
		header.Typeflag = tar.TypeDir
		header.Name += "/"
		c.dirs++
		return c.tar.WriteHeader(header)
	case fs.ModeSymlink:
		target, err := root.Readlink(rel)
		if err != nil {
			return err
		}
		header.Typeflag = tar.TypeSymlink
		header.Linkname = target
		c.files++
		return c.tar.WriteHeader(header)
	case 0:
		c.files++
		if first, ok := c.firstLink(header.Name, info); ok {
			header.Typeflag = tar.TypeLink
			header.Linkname = first
			return c.tar.WriteHeader(header)
		}
		header.Typeflag = tar.TypeReg
		header.Size = info.Size()
		header.ModTime = info.ModTime()
		return c.addContent(ctx, root, rel, header, info)
	default:
		return nil
	}
}

// firstLink returns the entry already written for the same file, if any.
func (c *creator) firstLink(name string, info fs.FileInfo) (string, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink < 2 {
		return "", false
	}
	id := inode{dev: uint64(stat.Dev), ino: stat.Ino}
	if first, ok := c.links[id]; ok {
		return first, true
	}
	c.links[id] = name
	return "", false
}

func (c *creator) addContent(ctx context.Context, root *os.Root, rel string, header *tar.Header, info fs.FileInfo) error {
	file, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) || opened.Size() != header.Size {
		return fmt.Errorf("archive: %s changed while being archived", rel)
	}
	if err := c.tar.WriteHeader(header); err != nil {
		return err
	}
	if _, err := io.CopyN(c.tar, contextReader{ctx, file}, header.Size); err != nil {
		return fmt.Errorf("archive: read %s: %w", rel, err)
	}
	return nil
}
