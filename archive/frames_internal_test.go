package archive

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// failingWriter fails once, after some writes. Later ones succeed, so the failure
// must be noticed right then.
type failingWriter struct{ left int }

var errFull = errors.New("full")

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.left--; w.left == -1 {
		return 0, errFull
	}
	return len(p), nil
}

// Every frame is one write, and no failure of any may be lost.
func TestFrameWriterReportsErrors(t *testing.T) {
	const frames = 4
	content := make([]byte, (frames-1)*frameSize+1)
	for left := range frames + 1 {
		for _, workers := range []int{1, 2, 8} {
			f, err := newFrameWriter(&failingWriter{left})
			if err != nil {
				t.Fatal(err)
			}
			f.workers = workers
			if _, err = f.Write(content); err == nil {
				err = f.finish()
			}
			if want := left < frames; errors.Is(err, errFull) != want {
				t.Errorf("%d writes, %d workers: error = %v, want one: %t", left, workers, err, want)
			}
		}
	}
}

func TestFrameWriterDoesNotDependOnWorkers(t *testing.T) {
	content := make([]byte, 3*frameSize)
	for i := range content {
		content[i] = byte(i >> 9 & 0xff)
	}
	var first []byte
	for _, workers := range []int{1, 3} {
		var out bytes.Buffer
		f, err := newFrameWriter(&out)
		if err != nil {
			t.Fatal(err)
		}
		f.workers = workers
		// In pieces that do not fit the frames.
		for rest := content; len(rest) > 0; rest = rest[min(len(rest), 1_000_003):] {
			if _, err := f.Write(rest[:min(len(rest), 1_000_003)]); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.finish(); err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = out.Bytes()
		}
		if !bytes.Equal(out.Bytes(), first) {
			t.Error("the output depends on the number of workers")
		}
	}
	r, err := zstd.NewReader(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, content) {
		t.Errorf("read %d other bytes, error = %v", len(got), err)
	}
}
