package archive_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/illumination-k/hakoniwa/archive"
)

// What is exactly at a limit passes on both sides, and one less fails on both
// sides with the same error.
func TestLimitsOfFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "sub/big", strings.Repeat("x", 3000))
	write(t, dir, "small", "x")
	must(t, os.Mkdir(filepath.Join(dir, "empty-dir"), 0o750))
	must(t, os.Symlink("small", filepath.Join(dir, "symlink")))
	must(t, os.Link(filepath.Join(dir, "small"), filepath.Join(dir, "zhard")))
	content := read(t, create(t, dir).Path)

	for name, test := range map[string]struct {
		exact, below archive.Options
		want         error
	}{
		"files":       {archive.Options{MaxFiles: 6}, archive.Options{MaxFiles: 5}, archive.ErrTooManyFiles},
		"single file": {archive.Options{MaxSingleFile: 3000}, archive.Options{MaxSingleFile: 2999}, archive.ErrFileTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			if _, err := archive.Create(t.Context(), dir, temp, test.below); !errors.Is(err, test.want) {
				t.Errorf("Create: error = %v, want %v", err, test.want)
			}
			if got := tree(t, temp); len(got) != 0 {
				t.Errorf("Create left behind %q", got)
			}
			_, err := archive.Create(t.Context(), dir, temp, test.exact)
			must(t, err)

			if err := archive.Extract(t.Context(), bytes.NewReader(content), t.TempDir(), test.below); !errors.Is(err, test.want) {
				t.Errorf("Extract: error = %v, want %v", err, test.want)
			}
			must(t, archive.Extract(t.Context(), bytes.NewReader(content), t.TempDir(), test.exact))
		})
	}
}

// FileCount is reported without directories, although MaxFiles counts them.
func TestMaxFilesCountsDirectories(t *testing.T) {
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "a/b/c"), 0o750))
	opts := archive.Options{MaxFiles: 3}
	file, err := archive.Create(t.Context(), dir, t.TempDir(), opts)
	must(t, err)
	if file.FileCount != 0 || file.Empty {
		t.Errorf("file = %+v, want no files, but not empty", file)
	}
	must(t, archive.Extract(t.Context(), bytes.NewReader(read(t, file.Path)), t.TempDir(), opts))
	write(t, dir, "file", "x")
	if _, err := archive.Create(t.Context(), dir, t.TempDir(), opts); !errors.Is(err, archive.ErrTooManyFiles) {
		t.Errorf("one file more: error = %v, want ErrTooManyFiles", err)
	}
}

func TestNegativeLimitsAreInvalid(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "file", "x")
	content := read(t, create(t, dir).Path)
	for _, limit := range []int64{-1, math.MinInt64} {
		for name, opts := range map[string]archive.Options{
			"MaxBytes":      {MaxBytes: limit},
			"MaxFiles":      {MaxFiles: limit},
			"MaxSingleFile": {MaxSingleFile: limit},
		} {
			temp, restored := t.TempDir(), t.TempDir()
			if _, err := archive.Create(t.Context(), dir, temp, opts); !errors.Is(err, archive.ErrInvalid) {
				t.Errorf("Create with %s = %d: error = %v, want ErrInvalid", name, limit, err)
			}
			if err := archive.Extract(t.Context(), bytes.NewReader(content), restored, opts); !errors.Is(err, archive.ErrInvalid) {
				t.Errorf("Extract with %s = %d: error = %v, want ErrInvalid", name, limit, err)
			}
			if got := append(tree(t, temp), tree(t, restored)...); len(got) != 0 {
				t.Errorf("%s = %d: left behind %q", name, limit, got)
			}
		}
	}
}

func TestZeroOptionsAreUnlimited(t *testing.T) {
	dir := richTree(t)
	file, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{})
	must(t, err)
	restored := t.TempDir()
	t.Cleanup(func() { _ = chmod(filepath.Join(restored, "readonly"), 0o755) })
	must(t, archive.Extract(t.Context(), bytes.NewReader(read(t, file.Path)), restored, archive.Options{}))
	if file.SHA256 != create(t, dir).SHA256 {
		t.Error("the limits change the archive")
	}
}

func TestExtractLimitsCraftedArchives(t *testing.T) {
	for name, typeflag := range map[string]byte{"files": tar.TypeReg, "directories": tar.TypeDir} {
		many := make([]tar.Header, 0, 1000)
		for i := range 1000 {
			many = append(many, tar.Header{Typeflag: typeflag, Name: fmt.Sprintf("workspace/%03d", i)})
		}
		dir := t.TempDir()
		err := archive.Extract(t.Context(), bytes.NewReader(pack(t, many...)), dir, archive.Options{MaxFiles: 10})
		if !errors.Is(err, archive.ErrTooManyFiles) {
			t.Errorf("many empty %s: error = %v, want ErrTooManyFiles", name, err)
		}
		if got := len(tree(t, dir)); got != 10 {
			t.Errorf("%d %s were created, want to stop after 10", got, name)
		}
	}

	// It occupies nothing in the archive, so MaxBytes alone is not enough.
	err := archive.Extract(t.Context(), bytes.NewReader(sparseBomb(t)), t.TempDir(), archive.Options{MaxSingleFile: 1000})
	if !errors.Is(err, archive.ErrFileTooLarge) {
		t.Errorf("sparse file: error = %v, want ErrFileTooLarge", err)
	}
}

// An entry that is both invalid and over a limit makes the archive invalid.
func TestExtractChecksStructureBeforeLimits(t *testing.T) {
	file := tar.Header{Typeflag: tar.TypeReg, Name: "workspace/file"}
	for name, entry := range map[string]tar.Header{
		"path outside":      {Typeflag: tar.TypeReg, Name: "workspace/../evil", Size: 100},
		"missing parent":    {Typeflag: tar.TypeReg, Name: "workspace/a/b", Size: 100},
		"device":            {Typeflag: tar.TypeChar, Name: "workspace/null"},
		"symlink to none":   {Typeflag: tar.TypeSymlink, Name: "workspace/link"},
		"hard link to none": {Typeflag: tar.TypeLink, Name: "workspace/link", Linkname: "workspace/missing"},
	} {
		content := pack(t, file, entry)
		err := archive.Extract(t.Context(), bytes.NewReader(content), t.TempDir(), archive.Options{MaxFiles: 1, MaxSingleFile: 10})
		if !errors.Is(err, archive.ErrInvalid) {
			t.Errorf("%s: error = %v, want ErrInvalid", name, err)
		}
	}
}
