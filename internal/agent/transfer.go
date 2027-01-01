package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
	"github.com/illumination-k/hakoniwa/internal/archive"
)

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

func (a *Agent) upload(ctx context.Context, archived *archive.File, upload agentapi.UploadRequest) error {
	file, err := os.Open(archived.Path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	req, err := newStorageRequest(ctx, http.MethodPut, upload.URL, file)
	if err != nil {
		return err
	}
	if upload.Headers != nil {
		req.Header = upload.Headers.Clone()
	}
	// net/http takes the length from here and ignores the header.
	req.ContentLength = archived.Size
	resp, err := a.doStorage(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// download writes the object to file and checks that it is the expected one.
func (a *Agent) download(ctx context.Context, file io.Writer, rawURL string, sum [sha256.Size]byte, size int64) error {
	req, err := newStorageRequest(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := a.doStorage(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ContentLength >= 0 && resp.ContentLength != size {
		return corrupt(fmt.Sprintf("archive has %d bytes, want %d", resp.ContentLength, size))
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(resp.Body, size+1))
	switch {
	case err != nil:
		return storageError(fmt.Errorf("download: %w", err))
	case n != size:
		return corrupt(fmt.Sprintf("archive does not have the expected %d bytes", size))
	case !bytes.Equal(hash.Sum(nil), sum[:]):
		return corrupt("archive does not match its SHA-256")
	}
	return nil
}

// newStorageRequest and doStorage keep presigned URLs, which are credentials,
// out of error messages.

func newStorageRequest(ctx context.Context, method, rawURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil || req.URL.Host == "" {
		return nil, badRequest("url is malformed")
	}
	return req, nil
}

// doStorage returns only successful responses.
func (a *Agent) doStorage(req *http.Request) (*http.Response, error) {
	resp, err := a.storage.Do(req)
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

func storageError(err error) error {
	return &agentapi.Error{Status: http.StatusBadGateway, Code: agentapi.CodeStorage, Message: err.Error()}
}
