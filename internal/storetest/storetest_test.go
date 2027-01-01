package storetest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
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

// The suite is only worth running if it fails for backends that do not hold
// up, so check that it does.
func TestSuiteDetectsBrokenBackends(t *testing.T) {
	tests := []struct {
		name     string
		cases    []testCase
		breakIt  func(*fake.Store) Store
		caughtBy []string
	}{
		{
			"uploads are not verified",
			allCases(),
			func(s *fake.Store) Store {
				s.AcceptAnyUpload = true
				return s
			},
			[]string{
				"presign/put_rejects_tampered_content",
				"presign/put_rejects_tampered_content_and_checksum",
				"presign/put_rejects_missing_checksum",
				"presign/put_rejects_longer_content",
				"presign/put_rejects_shorter_content",
			},
		},
		{
			"If-None-Match is ignored",
			allCases(),
			func(s *fake.Store) Store { return overwritingStore{s} },
			[]string{
				"bucket/create_is_exclusive",
				"bucket/concurrent_create_has_one_winner",
				"state/append_conflict_and_retry",
				"state/commit_conflict_and_retry",
			},
		},
		{
			"only the first page is listed",
			allCases(),
			func(s *fake.Store) Store { return onePageStore{s} },
			[]string{"bucket/list_is_complete_and_sorted"},
		},
		{
			"unverified uploads replace objects",
			unboundCases(),
			func(s *fake.Store) Store {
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
			store := tt.breakIt(inner)
			var caughtBy []string
			for _, c := range tt.cases {
				if err := runCase(t, store, c); err != nil {
					caughtBy = append(caughtBy, c.name)
				}
			}
			if got, want := strings.Join(caughtBy, "\n"), strings.Join(tt.caughtBy, "\n"); got != want {
				t.Errorf("failing cases:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

type overwritingStore struct{ *fake.Store }

func (s overwritingStore) Create(ctx context.Context, key string, body []byte) error {
	return errors.Join(s.Delete(ctx, key), ignoreConflict(s.Store.Create(ctx, key, body)))
}

func ignoreConflict(err error) error {
	if errors.Is(err, hakoniwa.ErrConflict) {
		return nil
	}
	return err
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
