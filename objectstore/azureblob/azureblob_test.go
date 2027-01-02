package azureblob_test

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/objectstore/azureblob"
	"github.com/illumination-k/hakoniwa/objectstore/objecttest"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
	"github.com/illumination-k/hakoniwa/statestore/objstate/buckettest"
	"github.com/illumination-k/hakoniwa/statestore/statetest"
)

// TestConformance runs against real storage or Azurite; the container must
// exist.
func TestConformance(t *testing.T) {
	containerURL := os.Getenv("HK_TEST_AZURE_CONTAINER_URL")
	if containerURL == "" {
		t.Skip("HK_TEST_AZURE_CONTAINER_URL is not set")
	}
	store, err := azureblob.New(azureblob.Config{
		ContainerURL: containerURL,
		AccountName:  os.Getenv("HK_TEST_AZURE_ACCOUNT_NAME"),
		AccountKey:   os.Getenv("HK_TEST_AZURE_ACCOUNT_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	objecttest.RunUnbound(t, store, "a shared-key SAS carries neither a SHA-256 nor a length")
	buckettest.Run(t, store)
	statetest.Run(t, objstate.New(store))
}

func newStore(t *testing.T, handler http.HandlerFunc) *azureblob.Store {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	store, err := azureblob.New(azureblob.Config{
		ContainerURL: server.URL + "/account/container",
		AccountName:  "account",
		AccountKey:   base64.StdEncoding.EncodeToString([]byte("key")),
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
		w.Header().Set("X-Ms-Error-Code", code)
		w.WriteHeader(status)
	})
	create := func() error { return store.Create(t.Context(), "k", []byte("x")) }
	head := func() error {
		_, err := store.Head(t.Context(), "k")
		return err
	}
	tests := []struct {
		status int
		code   string
		call   func() error
		want   error // nil means neither sentinel
	}{
		{409, "BlobAlreadyExists", create, hakoniwa.ErrConflict},
		{412, "ConditionNotMet", create, hakoniwa.ErrConflict},
		{403, "AuthorizationFailure", create, nil},
		{404, "BlobNotFound", head, hakoniwa.ErrNotFound},
		{404, "ContainerNotFound", head, nil},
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

func TestPresignedURLsGrantTheMinimum(t *testing.T) {
	store := newStore(t, nil)
	put, err := store.PresignPut(t.Context(), "ns/k", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	get, err := store.PresignGet(t.Context(), "ns/k", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// "c" creates but cannot overwrite; "sr=b" limits the URL to one blob.
	for rawURL, permission := range map[string]string{put.URL: "c", get: "r"} {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if sp, sr := u.Query().Get("sp"), u.Query().Get("sr"); sp != permission || sr != "b" {
			t.Errorf("%s: sp=%q sr=%q, want sp=%q sr=\"b\"", u.Path, sp, sr, permission)
		}
	}
	if got := put.SignedHeaders.Get("X-Ms-Blob-Type"); got != "BlockBlob" {
		t.Errorf("X-Ms-Blob-Type = %q, want BlockBlob", got)
	}
	if got := put.SignedHeaders.Get("X-Ms-Version"); got != "2024-11-04" {
		t.Errorf("X-Ms-Version = %q, want 2024-11-04", got)
	}
	for _, size := range []int64{0, -1} {
		if _, err := store.PresignPut(t.Context(), "ns/k", nil, size, time.Minute); err == nil {
			t.Errorf("size %d: accepted", size)
		}
	}
}
