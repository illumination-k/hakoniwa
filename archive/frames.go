package archive

import (
	"io"
	"runtime"

	"github.com/klauspost/compress/zstd"
)

// frameSize is how much of the tar stream goes into each zstd frame. It is a
// constant so that the output does not depend on the machine.
const frameSize = 8 << 20

// frameWriter compresses a stream as independent zstd frames, several at a time.
// Frames in a row are ordinary zstd. After an error it must not be used again.
type frameWriter struct {
	w       io.Writer
	encoder *zstd.Encoder
	frame   []byte
	pending []chan []byte // compressed frames in their order
	workers int
}

func newFrameWriter(w io.Writer) (*frameWriter, error) {
	workers := runtime.GOMAXPROCS(0)
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(workers))
	if err != nil {
		return nil, err
	}
	return &frameWriter{w: w, encoder: encoder, workers: workers}, nil
}

func (f *frameWriter) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		n := min(frameSize-len(f.frame), len(p)-written)
		f.frame = append(f.frame, p[written:written+n]...)
		written += n
		if len(f.frame) == frameSize {
			if err := f.compress(); err != nil {
				return written, err
			}
			f.frame = make([]byte, 0, frameSize) // there is probably more to come
		}
	}
	return written, nil
}

// compress starts to compress the current frame.
func (f *frameWriter) compress() error {
	if len(f.pending) == f.workers {
		if err := f.writeOldest(); err != nil {
			return err
		}
	}
	frame, compressed := f.frame, make(chan []byte, 1)
	f.frame = nil
	f.pending = append(f.pending, compressed)
	go func() { compressed <- f.encoder.EncodeAll(frame, nil) }()
	return nil
}

func (f *frameWriter) writeOldest() error {
	compressed := <-f.pending[0]
	f.pending = f.pending[1:]
	_, err := f.w.Write(compressed)
	return err
}

// finish writes what is left. It does not close the underlying writer.
func (f *frameWriter) finish() error {
	if len(f.frame) > 0 {
		if err := f.compress(); err != nil {
			return err
		}
	}
	for len(f.pending) > 0 {
		if err := f.writeOldest(); err != nil {
			return err
		}
	}
	return nil
}
