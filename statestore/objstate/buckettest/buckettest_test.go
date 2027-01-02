package buckettest

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/fake"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

func TestFakeStore(t *testing.T) {
	store := fake.NewStore()
	t.Cleanup(store.Close)
	Run(t, store)
}

// The suite is only worth running if it fails for implementations that do not
// hold up, so check that it does.
func TestSuiteDetectsBrokenBuckets(t *testing.T) {
	tests := []struct {
		name     string
		breakIt  func(*fake.Store) objstate.Bucket
		caughtBy []string
	}{
		{
			"If-None-Match is ignored",
			func(s *fake.Store) objstate.Bucket { return overwritingStore{s} },
			[]string{"bucket/create_is_exclusive", "bucket/concurrent_create_has_one_winner"},
		},
		{
			"only the first page is listed",
			func(s *fake.Store) objstate.Bucket { return onePageStore{s} },
			[]string{"bucket/list_is_complete_and_sorted"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := fake.NewStore()
			t.Cleanup(inner.Close)
			if got := suite.Failing(t, tt.breakIt(inner)); !slices.Equal(got, tt.caughtBy) {
				t.Errorf("failing cases = %q, want %q", got, tt.caughtBy)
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

type onePageStore struct{ *fake.Store }

func (s onePageStore) List(ctx context.Context, prefix string) ([]hakoniwa.ObjectInfo, error) {
	objects, err := s.Store.List(ctx, prefix)
	return objects[:min(len(objects), 1000)], err
}
