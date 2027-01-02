package s3_test

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/objectstore/objecttest"
	"github.com/illumination-k/hakoniwa/objectstore/s3"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
	"github.com/illumination-k/hakoniwa/statestore/objstate/buckettest"
	"github.com/illumination-k/hakoniwa/statestore/statetest"
)

// TestConformance runs against real storage. Credentials come from the usual
// AWS variables (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY); the bucket must
// exist.
func TestConformance(t *testing.T) {
	endpoint := os.Getenv("HK_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("HK_TEST_S3_ENDPOINT is not set")
	}
	store, err := s3.New(t.Context(), s3.Config{
		Bucket:       os.Getenv("HK_TEST_S3_BUCKET"),
		Region:       os.Getenv("HK_TEST_S3_REGION"),
		Endpoint:     endpoint,
		UsePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	objecttest.Run(t, store)
	buckettest.Run(t, store)
	statetest.Run(t, objstate.New(store))
}

// newStore returns a Store talking to handler.
func newStore(t *testing.T, handler http.HandlerFunc, presignEndpoint string) *s3.Store {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	store, err := s3.New(t.Context(), s3.Config{
		Bucket:          "bucket",
		Region:          "us-east-1",
		Endpoint:        server.URL,
		PresignEndpoint: presignEndpoint,
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestErrorMapping(t *testing.T) {
	var (
		status int
		code   string
	)
	store := newStore(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
	}, "")
	create := func() error { return store.Create(t.Context(), "k", []byte("x")) }
	get := func() error {
		_, err := store.Get(t.Context(), "k")
		return err
	}
	tests := []struct {
		status int
		code   string
		call   func() error
		want   error // nil means neither sentinel
	}{
		{412, "PreconditionFailed", create, hakoniwa.ErrConflict},
		{409, "ConditionalRequestConflict", create, hakoniwa.ErrConflict},
		{409, "OperationAborted", create, nil},
		{403, "AccessDenied", create, nil},
		{404, "NoSuchKey", get, hakoniwa.ErrNotFound},
		{404, "NoSuchBucket", get, nil},
	}
	for _, tt := range tests {
		status, code = tt.status, tt.code
		err := tt.call()
		if err == nil {
			t.Errorf("%s: no error", tt.code)
		}
		for _, sentinel := range []error{hakoniwa.ErrConflict, hakoniwa.ErrNotFound} {
			if got, want := errors.Is(err, sentinel), errors.Is(tt.want, sentinel); got != want {
				t.Errorf("%s: errors.Is(%v, %v) = %v, want %v", tt.code, err, sentinel, got, want)
			}
		}
	}
}

func TestCreateIsConditional(t *testing.T) {
	var got string
	store := newStore(t, func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Get("If-None-Match") }, "")
	if err := store.Create(t.Context(), "k", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if got != "*" {
		t.Errorf("If-None-Match = %q, want *", got)
	}
}

func TestPresignPutSignsContent(t *testing.T) {
	store := newStore(t, nil, "https://storage.example")
	sum := sha256.Sum256([]byte("hello"))
	req, err := store.PresignPut(t.Context(), "ns/k", sum[:], 5, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != "https://storage.example/bucket/ns/k" {
		t.Errorf("URL = %s, want it on PresignEndpoint", got)
	}
	query := u.Query()
	if got, want := query.Get("X-Amz-SignedHeaders"), "content-length;host;x-amz-checksum-sha256"; got != want {
		t.Errorf("signed headers = %q, want %q", got, want)
	}
	if got := query.Get("X-Amz-Expires"); got != "60" {
		t.Errorf("expires = %q, want 60", got)
	}
	if strings.Contains(strings.ToLower(u.RawQuery), "crc32") {
		t.Errorf("URL carries a CRC32 of the empty body: %s", req.URL)
	}
	if got, want := req.SignedHeaders.Get("X-Amz-Checksum-Sha256"), base64.StdEncoding.EncodeToString(sum[:]); got != want {
		t.Errorf("checksum header = %q, want %q", got, want)
	}
	if got := req.SignedHeaders.Get("Content-Length"); got != "5" {
		t.Errorf("Content-Length = %q, want 5", got)
	}
	if _, ok := req.SignedHeaders["Host"]; ok {
		t.Error("SignedHeaders contains Host")
	}
}

func TestPresignPutRejectsEmptyContent(t *testing.T) {
	store := newStore(t, nil, "")
	sum := sha256.Sum256(nil)
	if _, err := store.PresignPut(t.Context(), "k", sum[:], 0, time.Minute); err == nil {
		t.Error("accepted a size that cannot be signed")
	}
}

func TestPresignEndpointDefaultsToEndpoint(t *testing.T) {
	store := newStore(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) }, "")
	presigned, err := store.PresignGet(t.Context(), "k", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(presigned, "http://127.0.0.1:") {
		t.Errorf("URL = %s, want it on Endpoint", presigned)
	}
}

func TestListFollowsPages(t *testing.T) {
	store := newStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("continuation-token") == "" {
			_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>t</NextContinuationToken>` +
				`<Contents><Key>a/1</Key></Contents><CommonPrefixes><Prefix>a/</Prefix></CommonPrefixes></ListBucketResult>`))
			return
		}
		_, _ = w.Write([]byte(`<ListBucketResult><Contents><Key>b/1</Key></Contents>` +
			`<CommonPrefixes><Prefix>b/</Prefix></CommonPrefixes></ListBucketResult>`))
	}, "")
	objects, err := store.List(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || objects[0].Key != "a/1" || objects[1].Key != "b/1" {
		t.Errorf("List = %+v, want a/1 and b/1", objects)
	}
	dirs, err := store.ListDirs(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 2 || dirs[0] != "a/" || dirs[1] != "b/" {
		t.Errorf("ListDirs = %q, want a/ and b/", dirs)
	}
}
