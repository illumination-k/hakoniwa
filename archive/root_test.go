package archive_test

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/illumination-k/hakoniwa/archive"
)

func TestRoot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	for option, want := range map[string]string{"": "workspace", "workspace": "workspace", "shared": "shared"} {
		file, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{Root: option})
		if err != nil {
			t.Fatal(err)
		}
		open := func() *os.File {
			r, openErr := os.Open(file.Path)
			if openErr != nil {
				t.Fatal(openErr)
			}
			t.Cleanup(func() { _ = r.Close() })
			return r
		}
		decompressor, err := zstd.NewReader(open())
		if err != nil {
			t.Fatal(err)
		}
		defer decompressor.Close()
		for entries := tar.NewReader(decompressor); ; {
			header, err := entries.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(header.Name, want+"/") {
				t.Errorf("root %q: entry %q", option, header.Name)
			}
		}

		restored := t.TempDir()
		if err := archive.Extract(t.Context(), open(), restored, archive.Options{Root: option}); err != nil {
			t.Errorf("root %q: %v", option, err)
		}
		// This includes the target of the hard link.
		if content, err := os.ReadFile(filepath.Join(restored, "b")); err != nil || string(content) != "content" { //nolint:gosec // written by the test
			t.Errorf("root %q: %q, %v", option, content, err)
		}
		if err := archive.Extract(t.Context(), open(), t.TempDir(), archive.Options{Root: "other"}); !errors.Is(err, archive.ErrInvalid) {
			t.Errorf("root %q extracted as another: %v, want ErrInvalid", option, err)
		}
	}
	for _, root := range []string{".", "..", "a/b", "/", "a\x00"} {
		if _, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{Root: root}); !errors.Is(err, archive.ErrInvalid) {
			t.Errorf("root %q: %v, want ErrInvalid", root, err)
		}
	}
}
