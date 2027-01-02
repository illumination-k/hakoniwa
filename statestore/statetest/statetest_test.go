package statetest

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/fake"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

// The suite is only worth running if it fails for implementations that do not
// hold up, so check that it does.
func TestSuiteDetectsBrokenStores(t *testing.T) {
	store := fake.NewStore()
	t.Cleanup(store.Close)
	got := suite.Failing(t, objstate.New(overwritingStore{store}))
	want := []string{
		"state/append_conflict_and_retry",
		"state/concurrent_append_has_one_winner",
		"state/commit_conflict_and_retry",
	}
	if !slices.Equal(got, want) {
		t.Errorf("failing cases = %q, want %q", got, want)
	}
}

// overwritingStore ignores If-None-Match.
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
