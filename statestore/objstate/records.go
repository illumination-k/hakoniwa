package objstate

import (
	"context"
	"fmt"
	"strings"

	"github.com/illumination-k/hakoniwa"
)

// CreateRecord and GetRecord are what hakoniwa.SharedConfig needs in addition to
// hakoniwa.StateStore. They only work below hakoniwa.InternalPrefix.

// CreateRecord stores body at key only if key does not exist. Otherwise it returns
// hakoniwa.ErrConflict.
func (s *Store) CreateRecord(ctx context.Context, key string, body []byte) error {
	if err := checkRecordKey(key); err != nil {
		return err
	}
	return s.bucket.Create(ctx, key, body)
}

// GetRecord returns hakoniwa.ErrNotFound if key does not exist.
func (s *Store) GetRecord(ctx context.Context, key string) ([]byte, error) {
	if err := checkRecordKey(key); err != nil {
		return nil, err
	}
	return s.bucket.Get(ctx, key)
}

func checkRecordKey(key string) error {
	if !strings.HasPrefix(key, hakoniwa.InternalPrefix) {
		return fmt.Errorf("%w: record outside of %s", hakoniwa.ErrInvalidArgument, hakoniwa.InternalPrefix)
	}
	return nil
}
