package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Target is a presigned PUT.
type Target struct {
	URL string
	// Headers are sent exactly as given.
	Headers http.Header
}

// Layer has the chunks of a layer, in order.
type Layer struct {
	Chunks []Source
}

// Source is where to get a chunk.
type Source struct {
	// URL is a presigned GET.
	URL string
	Chunk
}

var storage = newStorageClient()

func newStorageClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck,forcetypeassert // documented type
	// The archive must arrive byte by byte as it was stored.
	transport.DisableCompression = true
	return &http.Client{
		Transport: transport,
		// A presigned request is valid for one location only.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Put uploads part. Failures other than a malformed URL are an ErrStorage, and none
// reveals the URL.
func Put(ctx context.Context, part *io.SectionReader, target Target) error {
	req, err := newStorageRequest(ctx, http.MethodPut, target.URL, part)
	if err != nil {
		return err
	}
	if target.Headers != nil {
		req.Header = target.Headers.Clone()
	}
	// net/http takes the length from here and ignores the header.
	req.ContentLength = part.Size()
	resp, err := doStorage(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// layerReader downloads a layer, one chunk after the other. It only comes to an
// end if all of them are as announced.
type layerReader struct {
	ctx    context.Context //nolint:containedctx // for the duration of one restore
	chunks []Source        // the first one is that of body, if that is set

	body io.ReadCloser
	hash hash.Hash
	read int64
}

func (l *layerReader) Read(p []byte) (int, error) {
	for {
		if len(l.chunks) == 0 {
			return 0, io.EOF
		}
		if l.body == nil {
			if err := l.open(l.chunks[0]); err != nil {
				return 0, err
			}
		}
		n, err := l.body.Read(p)
		l.hash.Write(p[:n])
		l.read += int64(n)
		if errors.Is(err, io.EOF) || l.read > l.chunks[0].Bytes {
			err = l.next()
		} else if err != nil {
			err = storageError(fmt.Errorf("download: %w", err))
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
}

func (l *layerReader) open(chunk Source) error {
	req, err := newStorageRequest(l.ctx, http.MethodGet, chunk.URL, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := doStorage(req) //nolint:bodyclose // closed by close
	if err != nil {
		return err
	}
	l.body, l.hash, l.read = resp.Body, sha256.New(), 0
	return nil
}

// next checks the chunk that was read to its end.
func (l *layerReader) next() error {
	l.close()
	chunk := l.chunks[0]
	if l.read != chunk.Bytes {
		return fail(ErrCorrupt, fmt.Sprintf("chunk has %d bytes, want %d", l.read, chunk.Bytes))
	}
	if hex.EncodeToString(l.hash.Sum(nil)) != chunk.SHA256 {
		return fail(ErrCorrupt, "chunk does not match its SHA-256")
	}
	l.chunks = l.chunks[1:]
	return nil
}

func (l *layerReader) close() {
	if l.body != nil {
		_ = l.body.Close()
		l.body = nil
	}
}

// newStorageRequest and doStorage keep presigned URLs, which are credentials,
// out of error messages.

func newStorageRequest(ctx context.Context, method, rawURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil || req.URL.Host == "" {
		return nil, fail(ErrInvalidArgument, "url is malformed")
	}
	return req, nil
}

// doStorage returns only successful responses.
func doStorage(req *http.Request) (*http.Response, error) {
	resp, err := storage.Do(req)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return nil, storageError(fmt.Errorf("%s: %w", req.Method, err))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// The body of a storage error says why (an Azure error code, an S3
		// error code); it never contains the presigned URL or its signature.
		// Without it a 403 from the storage is not diagnosable at all.
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, storageError(fmt.Errorf("%s: unexpected status %d: %s",
			req.Method, resp.StatusCode, strings.TrimSpace(string(detail))))
	}
	return resp, nil
}

func storageError(err error) error { return &failure{ErrStorage, err} }
