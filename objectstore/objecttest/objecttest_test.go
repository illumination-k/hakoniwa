package objecttest

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/conformance"
	"github.com/illumination-k/hakoniwa/internal/fake"
)

func TestFakeStore(t *testing.T) {
	store := fake.NewStore()
	t.Cleanup(store.Close)
	Run(t, store)
}

func TestUnverifiedFakeStore(t *testing.T) {
	store := fake.NewStore()
	store.AcceptAnyUpload = true
	t.Cleanup(store.Close)
	RunUnbound(t, store, "the fake is told to accept anything")
}

// The suite is only worth running if it fails for implementations that do not
// hold up, so check that it does.
func TestSuiteDetectsBrokenStores(t *testing.T) {
	tests := []struct {
		name     string
		suite    conformance.Suite[hakoniwa.ObjectStore]
		breakIt  func(*fake.Store) hakoniwa.ObjectStore
		caughtBy []string
	}{
		{
			"uploads are not verified",
			boundSuite,
			func(s *fake.Store) hakoniwa.ObjectStore {
				s.AcceptAnyUpload = true
				return s
			},
			[]string{
				"presign/head_reports_verified_sha256",
				"presign/put_rejects_tampered_content",
				"presign/put_rejects_tampered_content_and_checksum",
				"presign/put_rejects_missing_checksum",
				"presign/put_rejects_longer_content",
				"presign/put_rejects_shorter_content",
			},
		},
		{
			"only the first page is listed",
			boundSuite,
			func(s *fake.Store) hakoniwa.ObjectStore { return onePageStore{s} },
			[]string{"object/list_is_complete_and_sorted"},
		},
		{
			"unverified uploads replace objects",
			unboundSuite,
			func(s *fake.Store) hakoniwa.ObjectStore {
				s.AcceptAnyUpload = true
				return replacingStore{s}
			},
			[]string{"presign/put_is_create_only"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := fake.NewStore()
			t.Cleanup(inner.Close)
			if got := tt.suite.Failing(t, tt.breakIt(inner)); !slices.Equal(got, tt.caughtBy) {
				t.Errorf("failing cases = %q, want %q", got, tt.caughtBy)
			}
		})
	}
}

type replacingStore struct{ *fake.Store }

func (s replacingStore) PresignPut(ctx context.Context, key string, sum []byte, size int64, ttl time.Duration) (*hakoniwa.PresignedRequest, error) {
	if err := s.Delete(ctx, key); err != nil {
		return nil, err
	}
	return s.Store.PresignPut(ctx, key, sum, size, ttl)
}

type onePageStore struct{ *fake.Store }

func (s onePageStore) List(ctx context.Context, prefix string) ([]hakoniwa.ObjectInfo, error) {
	objects, err := s.Store.List(ctx, prefix)
	return objects[:min(len(objects), 1000)], err
}
