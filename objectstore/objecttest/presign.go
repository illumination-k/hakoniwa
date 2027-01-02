package objecttest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/conformance"
)

const presignTTL = 5 * time.Minute

var announced = []byte("the announced archive content")

var presignCases = []conformance.Case[hakoniwa.ObjectStore]{
	{Name: "presign/put_accepts_announced_content", Check: checkPutAccepts},
	{Name: "presign/get_returns_content", Check: checkPresignGet},
}

// contentBindingCases need the storage itself to verify uploads.
var contentBindingCases = []conformance.Case[hakoniwa.ObjectStore]{
	{Name: "presign/head_reports_verified_sha256", Check: checkHeadSHA256},
	{Name: "presign/put_rejects_tampered_content", Check: checkPutRejects(func() upload {
		return upload{body: bytes.ToUpper(announced)}
	})},
	{Name: "presign/put_rejects_tampered_content_and_checksum", Check: checkPutRejects(func() upload {
		return upload{body: bytes.ToUpper(announced), forgeChecksum: true}
	})},
	{Name: "presign/put_rejects_missing_checksum", Check: checkPutRejects(func() upload {
		return upload{body: bytes.ToUpper(announced), dropChecksum: true}
	})},
	{Name: "presign/put_rejects_longer_content", Check: checkPutRejects(func() upload {
		return upload{body: append(bytes.Clone(announced), "..."...), forgeChecksum: true}
	})},
	{Name: "presign/put_rejects_shorter_content", Check: checkPutRejects(func() upload {
		return upload{body: announced[:len(announced)-1], forgeChecksum: true}
	})},
}

// createOnlyCases are what a store without content binding must guarantee
// instead.
var createOnlyCases = []conformance.Case[hakoniwa.ObjectStore]{
	{Name: "presign/put_is_create_only", Check: checkPutCreateOnly},
	{Name: "presign/head_reports_actual_size", Check: checkHeadActualSize},
}

// upload is what a client sends to a presigned URL.
type upload struct {
	body []byte
	// forgeChecksum recomputes the checksum header for body. Without it the
	// signed headers are sent unchanged.
	forgeChecksum bool
	dropChecksum  bool
}

func checkPutAccepts(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
	key := namespace + "/archive"
	if err := putAnnounced(ctx, store, key); err != nil {
		return err
	}
	info, err := store.Head(ctx, key)
	if err != nil {
		return err
	}
	if info.Size != int64(len(announced)) {
		return fmt.Errorf("head size = %d, want %d", info.Size, len(announced))
	}
	return wantBody(ctx, store, key, announced)
}

func checkHeadSHA256(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
	key := namespace + "/archive"
	if err := putAnnounced(ctx, store, key); err != nil {
		return err
	}
	info, err := store.Head(ctx, key)
	if err != nil {
		return err
	}
	if want := sha256.Sum256(announced); !bytes.Equal(info.SHA256, want[:]) {
		return fmt.Errorf("head sha256 = %x, want %x", info.SHA256, want)
	}
	return nil
}

func checkPutRejects(makeUpload func() upload) func(context.Context, hakoniwa.ObjectStore, string) error {
	return func(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
		// A backend that rejects everything must not pass.
		if err := putAnnounced(ctx, store, namespace+"/control"); err != nil {
			return fmt.Errorf("control upload: %w", err)
		}
		key := namespace + "/archive"
		status, response, err := put(ctx, store, key, makeUpload())
		if err != nil {
			return err
		}
		if status < 400 || status >= 500 {
			return fmt.Errorf("upload got status %d, want a 4xx rejection: %s", status, response)
		}
		_, err = store.Head(ctx, key)
		return conformance.WantError("head after rejected upload", err, hakoniwa.ErrNotFound)
	}
}

// checkPutCreateOnly makes sure that what Head reported cannot change later.
func checkPutCreateOnly(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
	key := namespace + "/archive"
	if err := putAnnounced(ctx, store, key); err != nil {
		return err
	}
	status, response, err := put(ctx, store, key, upload{body: bytes.ToUpper(announced)})
	if err != nil {
		return err
	}
	if status < 400 || status >= 500 {
		return fmt.Errorf("second upload got status %d, want a 4xx rejection: %s", status, response)
	}
	return wantBody(ctx, store, key, announced)
}

// checkHeadActualSize makes sure that a wrong length is noticed before commit.
func checkHeadActualSize(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
	key := namespace + "/archive"
	longer := append(bytes.Clone(announced), "..."...)
	status, response, err := put(ctx, store, key, upload{body: longer})
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("upload got status %d, although this store does not verify content: %s", status, response)
	}
	info, err := store.Head(ctx, key)
	if err != nil {
		return err
	}
	if info.Size != int64(len(longer)) {
		return fmt.Errorf("head size = %d, want the uploaded %d", info.Size, len(longer))
	}
	return nil
}

func checkPresignGet(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
	key := namespace + "/archive"
	if err := putAnnounced(ctx, store, key); err != nil {
		return err
	}
	return wantBody(ctx, store, key, announced)
}

// wantBody downloads key through a presigned URL.
func wantBody(ctx context.Context, store hakoniwa.ObjectStore, key string, want []byte) error {
	url, err := store.PresignGet(ctx, key, presignTTL)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}
	status, body, err := do(req)
	if err != nil {
		return err
	}
	if status != http.StatusOK || !bytes.Equal(body, want) {
		return fmt.Errorf("presigned get = %d %q, want 200 %q", status, body, want)
	}
	return nil
}

func putAnnounced(ctx context.Context, store hakoniwa.ObjectStore, key string) error {
	status, response, err := put(ctx, store, key, upload{body: announced})
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("upload of the announced content got status %d: %s", status, response)
	}
	return nil
}

// put presigns an upload of the announced content to key, then sends u.
func put(ctx context.Context, store hakoniwa.ObjectStore, key string, u upload) (status int, response []byte, err error) {
	sum := sha256.Sum256(announced)
	presigned, err := store.PresignPut(ctx, key, sum[:], int64(len(announced)), presignTTL)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, presigned.URL, bytes.NewReader(u.body))
	if err != nil {
		return 0, nil, err
	}
	// net/http sends the real length of the body, whatever Content-Length says.
	req.Header = presigned.SignedHeaders.Clone()
	if u.forgeChecksum || u.dropChecksum {
		if err := rewriteChecksum(req.Header, u, sum); err != nil {
			return 0, nil, err
		}
	}
	return do(req)
}

// rewriteChecksum finds the checksum header by its value, as its name differs
// between backends. Having none at all means nothing binds the content.
func rewriteChecksum(headers http.Header, u upload, signed [sha256.Size]byte) error {
	actual := sha256.Sum256(u.body)
	for name := range headers {
		switch {
		case !strings.Contains(strings.ToLower(name), "sha256"):
			continue
		case u.dropChecksum:
			headers.Del(name)
			return nil
		case headers.Get(name) == hex.EncodeToString(signed[:]):
			headers.Set(name, hex.EncodeToString(actual[:]))
			return nil
		case headers.Get(name) == base64.StdEncoding.EncodeToString(signed[:]):
			headers.Set(name, base64.StdEncoding.EncodeToString(actual[:]))
			return nil
		}
	}
	return errors.New("the presigned request has no signed SHA-256 header")
}

func do(req *http.Request) (status int, body []byte, err error) {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err = io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}
