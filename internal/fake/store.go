// Package fake provides in-memory implementations for tests.
package fake

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/illumination-k/hakoniwa"
)

const checksumHeader = "X-Fake-Checksum-Sha256"

// Store is an in-memory hakoniwa.ObjectStore and objstate.Bucket. Presigned
// URLs are served over real HTTP on a loopback port, so callers exercise the
// same code as with real storage.
type Store struct {
	// AcceptAnyUpload makes presigned uploads skip content verification but
	// never replace an object, and Head not report a SHA-256, like Azure Blob
	// Storage.
	AcceptAnyUpload bool

	server *httptest.Server

	mu      sync.Mutex
	objects map[string]object
	grants  map[string]grant
}

var _ hakoniwa.ObjectStore = (*Store)(nil)

type object struct {
	body     []byte
	modified time.Time
}

// grant is what one presigned URL allows.
type grant struct {
	method  string
	key     string
	sha256  []byte
	size    int64
	expires time.Time
}

// NewStore returns an empty Store. Call Close when done.
func NewStore() *Store {
	s := &Store{objects: map[string]object{}, grants: map[string]grant{}}
	s.server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Close stops serving presigned URLs.
func (s *Store) Close() {
	s.server.Close()
}

// Create implements objstate.Bucket.
func (s *Store) Create(_ context.Context, key string, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.objects[key]; ok {
		return fmt.Errorf("create %s: %w", key, hakoniwa.ErrConflict)
	}
	s.put(key, body)
	return nil
}

// Get implements objstate.Bucket.
func (s *Store) Get(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("get %s: %w", key, hakoniwa.ErrNotFound)
	}
	return bytes.Clone(o.body), nil
}

// Head implements hakoniwa.ObjectStore.
func (s *Store) Head(_ context.Context, key string) (*hakoniwa.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("head %s: %w", key, hakoniwa.ErrNotFound)
	}
	info := &hakoniwa.ObjectInfo{Key: key, Size: int64(len(o.body)), LastModified: o.modified}
	if !s.AcceptAnyUpload {
		sum := sha256.Sum256(o.body)
		info.SHA256 = sum[:]
	}
	return info, nil
}

// List implements hakoniwa.ObjectStore and objstate.Bucket.
func (s *Store) List(_ context.Context, prefix string) ([]hakoniwa.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var infos []hakoniwa.ObjectInfo
	for _, key := range slices.Sorted(maps.Keys(s.objects)) {
		if strings.HasPrefix(key, prefix) {
			o := s.objects[key]
			infos = append(infos, hakoniwa.ObjectInfo{Key: key, Size: int64(len(o.body)), LastModified: o.modified})
		}
	}
	return infos, nil
}

// ListDirs implements objstate.Bucket.
func (s *Store) ListDirs(_ context.Context, prefix string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dirs := map[string]struct{}{}
	for key := range s.objects {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			if dir, _, found := strings.Cut(rest, "/"); found {
				dirs[prefix+dir+"/"] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(dirs)), nil
}

// Delete implements hakoniwa.ObjectStore and objstate.Bucket.
func (s *Store) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

// PresignPut implements hakoniwa.ObjectStore.
func (s *Store) PresignPut(_ context.Context, key string, sum []byte, size int64, ttl time.Duration) (*hakoniwa.PresignedRequest, error) {
	url := s.grant(grant{method: http.MethodPut, key: key, sha256: bytes.Clone(sum), size: size, expires: time.Now().Add(ttl)})
	headers := http.Header{}
	headers.Set(checksumHeader, hex.EncodeToString(sum))
	headers.Set("Content-Length", strconv.FormatInt(size, 10))
	return &hakoniwa.PresignedRequest{URL: url, SignedHeaders: headers}, nil
}

// PresignGet implements hakoniwa.ObjectStore.
func (s *Store) PresignGet(_ context.Context, key string, ttl time.Duration) (string, error) {
	return s.grant(grant{method: http.MethodGet, key: key, expires: time.Now().Add(ttl)}), nil
}

func (s *Store) grant(g grant) string {
	token := rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grants[token] = g
	return s.server.URL + "/" + token
}

func (s *Store) put(key string, body []byte) {
	s.objects[key] = object{body: bytes.Clone(body), modified: time.Now()}
}

func (s *Store) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.grants[strings.TrimPrefix(r.URL.Path, "/")]
	if !ok || g.method != r.Method || time.Now().After(g.expires) {
		http.Error(w, "signature does not match", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet {
		o, found := s.objects[g.key]
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(o.body)
		return
	}
	if s.AcceptAnyUpload {
		if _, exists := s.objects[g.key]; exists {
			http.Error(w, "object already exists", http.StatusConflict)
			return
		}
	} else {
		sum := sha256.Sum256(body)
		if r.Header.Get(checksumHeader) != hex.EncodeToString(g.sha256) || r.ContentLength != g.size {
			http.Error(w, "signature does not match", http.StatusForbidden)
			return
		}
		if !bytes.Equal(sum[:], g.sha256) {
			http.Error(w, "checksum does not match", http.StatusBadRequest)
			return
		}
	}
	s.put(g.key, body)
}
