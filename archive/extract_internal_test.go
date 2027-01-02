package archive

import (
	"archive/tar"
	"bytes"
	"errors"
	"math"
	"os"
	"testing"
)

// The tar reader never returns more than the header announces, so only a header
// changed after reading it shows that the copied bytes are limited as well.
func TestExtractFileCountsCopiedBytes(t *testing.T) {
	var content bytes.Buffer
	w := tar.NewWriter(&content)
	if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "file", Size: 100_000}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, 100_000)); err != nil {
		t.Fatal(err)
	}
	r := tar.NewReader(&content)
	header, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	header.Size = 1

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	opts := Options{MaxSingleFile: 50_000}.withDefaults()
	x := extractor{root: root, tar: r, opts: opts, left: opts.MaxBytes}
	if err = x.extractFile(t.Context(), "file", 0o600, header); !errors.Is(err, ErrFileTooLarge) {
		t.Errorf("error = %v, want ErrFileTooLarge", err)
	}
	info, err := root.Stat("file")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > opts.MaxSingleFile {
		t.Errorf("wrote %d bytes, want at most %d", info.Size(), opts.MaxSingleFile)
	}
}

// Sizes that an archive claims can add up to more than an int64 holds.
func TestExtractFileReportsHugeSizes(t *testing.T) {
	opts := Options{}.withDefaults()
	x := extractor{opts: opts, left: opts.MaxBytes - 1}
	err := x.extractFile(t.Context(), "file", 0o600, &tar.Header{Name: "workspace/file", Size: math.MaxInt64})
	want := LimitError{Kind: LimitBytes, Limit: math.MaxInt64, Actual: math.MaxInt64, Entry: "workspace/file"}
	if got, ok := errors.AsType[*LimitError](err); !ok || *got != want {
		t.Errorf("error = %#v, want %#v", err, want)
	}
}
