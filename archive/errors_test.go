package archive_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/illumination-k/hakoniwa/archive"
)

var sentinels = []error{archive.ErrTooLarge, archive.ErrTooManyFiles, archive.ErrFileTooLarge, archive.ErrInvalid, path.ErrBadPattern}

// wantOnly checks that err belongs to one class of errors and to no other.
func wantOnly(t *testing.T, err, want error) {
	t.Helper()
	for _, sentinel := range sentinels {
		if got := errors.Is(err, sentinel); got != (sentinel == want) { //nolint:errorlint // the identity is what counts
			t.Errorf("errors.Is(%v, %v) = %t", err, sentinel, got)
		}
	}
}

func wantLimit(t *testing.T, err error, want archive.LimitError) {
	t.Helper()
	got, ok := errors.AsType[*archive.LimitError](err)
	if !ok {
		t.Fatalf("error = %v, want a LimitError", err)
	}
	if *got != want {
		t.Errorf("error = %+v, want %+v", *got, want)
	}
	wantOnly(t, err, map[archive.LimitKind]error{
		archive.LimitBytes:      archive.ErrTooLarge,
		archive.LimitFiles:      archive.ErrTooManyFiles,
		archive.LimitSingleFile: archive.ErrFileTooLarge,
	}[want.Kind])
}

func streamSize(t *testing.T, content []byte) int64 {
	t.Helper()
	decompressor, err := zstd.NewReader(bytes.NewReader(content))
	must(t, err)
	defer decompressor.Close()
	size, err := io.Copy(io.Discard, decompressor)
	must(t, err)
	return size
}

func TestLimitErrorDetails(t *testing.T) {
	const trailer = 1024 // ends every tar stream
	dir := t.TempDir()
	write(t, dir, "a/file", strings.Repeat("x", 3000)) // with 72 bytes of padding
	total := streamSize(t, read(t, create(t, dir).Path))
	write(t, dir, "b", "x")
	content := read(t, create(t, dir).Path)
	beforeB := total - trailer
	all := streamSize(t, content)

	for name, test := range map[string]struct {
		opts            archive.Options
		create, extract archive.LimitError
	}{
		"files": {
			archive.Options{MaxFiles: 1},
			archive.LimitError{Kind: archive.LimitFiles, Limit: 1, Actual: 2, Entry: "workspace/a/file"},
			archive.LimitError{Kind: archive.LimitFiles, Limit: 1, Actual: 2, Entry: "workspace/a/file"},
		},
		"directory": {
			archive.Options{MaxBytes: 511},
			// Create adds up the files first, before it writes anything.
			archive.LimitError{Kind: archive.LimitBytes, Limit: 511, Actual: 3000, Entry: "workspace/a/file"},
			archive.LimitError{Kind: archive.LimitBytes, Limit: 511, Actual: 512},
		},
		"single file": {
			archive.Options{MaxSingleFile: 2999},
			archive.LimitError{Kind: archive.LimitSingleFile, Limit: 2999, Actual: 3000, Entry: "workspace/a/file"},
			archive.LimitError{Kind: archive.LimitSingleFile, Limit: 2999, Actual: 3000, Entry: "workspace/a/file"},
		},
		// Create attributes padding to the file before it, Extract to none.
		"bytes in padding": {
			archive.Options{MaxBytes: beforeB - 1},
			archive.LimitError{Kind: archive.LimitBytes, Limit: beforeB - 1, Actual: beforeB, Entry: "workspace/a/file"},
			archive.LimitError{Kind: archive.LimitBytes, Limit: beforeB - 1, Actual: beforeB},
		},
		"bytes in trailer": {
			archive.Options{MaxBytes: all - 1},
			archive.LimitError{Kind: archive.LimitBytes, Limit: all - 1, Actual: all},
			archive.LimitError{Kind: archive.LimitBytes, Limit: all - 1, Actual: all},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := archive.Create(t.Context(), dir, t.TempDir(), test.opts)
			wantLimit(t, err, test.create)
			wantLimit(t, archive.Extract(t.Context(), bytes.NewReader(content), t.TempDir(), test.opts), test.extract)
		})
	}
}

// Extract limits both the sum of the file sizes and the stream, which is longer.
func TestExtractLimitErrorInContent(t *testing.T) {
	content := pack(t,
		tar.Header{Typeflag: tar.TypeReg, Name: "workspace/a", Size: 1000},
		tar.Header{Typeflag: tar.TypeReg, Name: "workspace/b", Size: 100_000})
	extract := func(maxBytes int64) error {
		return archive.Extract(t.Context(), bytes.NewReader(content), t.TempDir(), archive.Options{MaxBytes: maxBytes})
	}
	wantLimit(t, extract(100_999), archive.LimitError{Kind: archive.LimitBytes, Limit: 100_999, Actual: 101_000, Entry: "workspace/b"})

	err := extract(101_000)
	got, ok := errors.AsType[*archive.LimitError](err)
	if !ok {
		t.Fatalf("error = %v, want a LimitError", err)
	}
	// How far it gets depends on the size of the reads.
	if got.Actual <= 101_000 || got.Actual > streamSize(t, content) {
		t.Errorf("Actual = %d, want it above the limit and within the stream", got.Actual)
	}
	wantLimit(t, err, archive.LimitError{Kind: archive.LimitBytes, Limit: 101_000, Actual: got.Actual, Entry: "workspace/b"})
}

func TestInvalidErrorDetails(t *testing.T) {
	file := tar.Header{Typeflag: tar.TypeReg, Name: "workspace/file"}
	dir := t.TempDir()
	write(t, dir, "file", "x")
	valid := read(t, create(t, dir).Path)

	for name, test := range map[string]struct {
		content []byte
		opts    archive.Options
		entry   string
		cause   error
	}{
		"path outside":         {content: pack(t, tar.Header{Typeflag: tar.TypeReg, Name: "workspace/../evil"}), entry: "workspace/../evil"},
		"missing parent":       {content: pack(t, tar.Header{Typeflag: tar.TypeDir, Name: "workspace/a/b/"}), entry: "workspace/a/b"},
		"device":               {content: pack(t, tar.Header{Typeflag: tar.TypeChar, Name: "workspace/null"}), entry: "workspace/null"},
		"symlink to none":      {content: pack(t, tar.Header{Typeflag: tar.TypeSymlink, Name: "workspace/link"}), entry: "workspace/link"},
		"hard link outside":    {content: pack(t, tar.Header{Typeflag: tar.TypeLink, Name: "workspace/link", Linkname: "../evil"}), entry: "workspace/link"},
		"hard link to missing": {content: pack(t, tar.Header{Typeflag: tar.TypeLink, Name: "workspace/link", Linkname: "workspace/no"}), entry: "workspace/link"},
		"duplicate":            {content: pack(t, file, file), entry: "workspace/file", cause: fs.ErrExist},
		"garbage":              {content: []byte("not an archive"), cause: zstd.ErrMagicMismatch},
		"truncated content":    {content: truncated(t), entry: "workspace/file", cause: io.ErrUnexpectedEOF},
		"empty":                {},
		"negative limit":       {content: valid, opts: archive.Options{MaxFiles: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			err := archive.Extract(t.Context(), bytes.NewReader(test.content), t.TempDir(), test.opts)
			wantOnly(t, err, archive.ErrInvalid)
			got, ok := errors.AsType[*archive.InvalidError](err)
			if !ok {
				t.Fatalf("error = %v, want an InvalidError", err)
			}
			if got.Entry != test.entry || got.Msg == "" {
				t.Errorf("error = %+v, want entry %q and a message", *got, test.entry)
			}
			if !errors.Is(got.Err, test.cause) {
				t.Errorf("cause = %v, want %v", got.Err, test.cause)
			}
		})
	}

	_, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{MaxBytes: -1})
	wantOnly(t, err, archive.ErrInvalid)
	if _, ok := errors.AsType[*archive.InvalidError](err); !ok {
		t.Errorf("Create with a negative limit: error = %v, want an InvalidError", err)
	}
}

// truncated is a tar stream that ends within a file, in intact compression.
func truncated(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	compressor, err := zstd.NewWriter(&out)
	must(t, err)
	w := tar.NewWriter(compressor)
	must(t, w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "workspace/file", Size: 100}))
	_, err = w.Write(make([]byte, 50))
	must(t, err)
	must(t, compressor.Close())
	return out.Bytes()
}

func TestPatternErrorDetails(t *testing.T) {
	for _, pattern := range []string{"[", "![", ".ssh/", "./.env", "!a/../b", `.kube\/config`} {
		_, err := archive.Create(t.Context(), t.TempDir(), t.TempDir(), archive.Options{Patterns: []string{"ok", pattern}})
		wantOnly(t, err, path.ErrBadPattern)
		got, ok := errors.AsType[*archive.PatternError](err)
		if !ok {
			t.Errorf("%q: error = %v, want a PatternError", pattern, err)
			continue
		}
		if got.Pattern != pattern || !errors.Is(got.Err, path.ErrBadPattern) {
			t.Errorf("%q: error = %#v", pattern, got)
		}
	}
}

func TestErrorMessages(t *testing.T) {
	for want, err := range map[string]error{
		"archive: uncompressed size exceeds the limit: limit 10, actual 512":                       &archive.LimitError{Kind: archive.LimitBytes, Limit: 10, Actual: 512},
		"archive: number of files exceeds the limit: limit 100, actual 101, entry \"workspace/a\"": &archive.LimitError{Kind: archive.LimitFiles, Limit: 100, Actual: 101, Entry: "workspace/a"},
		"archive: size of a file exceeds the limit: limit 1, actual 2, entry \"workspace/a\"":      &archive.LimitError{Kind: archive.LimitSingleFile, Limit: 1, Actual: 2, Entry: "workspace/a"},
		"archive: LimitKind(0) exceeds the limit: limit 0, actual 0":                               &archive.LimitError{},
		"archive: invalid archive: empty":                                                          &archive.InvalidError{Msg: "empty"},
		"archive: invalid archive: entry \"a\": bad: file already exists":                          &archive.InvalidError{Entry: "a", Msg: "bad", Err: fs.ErrExist},
		"archive: pattern \"[\": syntax error in pattern":                                          &archive.PatternError{Pattern: "[", Err: path.ErrBadPattern},
	} {
		if got := err.Error(); got != want {
			t.Errorf("message = %q, want %q", got, want)
		}
	}
	wantOnly(t, &archive.LimitError{}, nil)
}

// The entry that Create names is the one in the archive, also for symlinks.
func TestLimitErrorNamesSymlink(t *testing.T) {
	dir := t.TempDir()
	must(t, os.Symlink("nowhere", filepath.Join(dir, "link")))
	_, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{MaxBytes: 1})
	wantLimit(t, err, archive.LimitError{Kind: archive.LimitBytes, Limit: 1, Actual: 512, Entry: "workspace/link"})
}
