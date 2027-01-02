// Package buckettest is the conformance suite for implementations of
// objstate.Bucket. One that fails any case cannot uphold the checkpoint
// protocol.
package buckettest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/conformance"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

var suite = conformance.Suite[objstate.Bucket]{
	Clean: conformance.DeleteObjects[objstate.Bucket],
	Cases: []conformance.Case[objstate.Bucket]{
		{Name: "bucket/create_is_exclusive", Check: checkCreateExclusive},
		{Name: "bucket/concurrent_create_has_one_winner", Check: checkConcurrentCreate},
		{Name: "bucket/read_after_create", Check: checkReadAfterCreate},
		{Name: "bucket/missing_key", Check: checkMissingKey},
		{Name: "bucket/list_is_complete_and_sorted", Check: checkListComplete},
		{Name: "bucket/list_dirs", Check: checkListDirs},
	},
}

// Run checks bucket against every case. It writes only under random
// namespaces and removes what it wrote, so a shared bucket is fine.
func Run(t *testing.T, bucket objstate.Bucket) {
	t.Helper()
	suite.Run(t, bucket)
}

func checkCreateExclusive(ctx context.Context, bucket objstate.Bucket, namespace string) error {
	key := namespace + "/key"
	if err := bucket.Create(ctx, key, []byte("first")); err != nil {
		return err
	}
	if err := conformance.WantError("second create", bucket.Create(ctx, key, []byte("second")), hakoniwa.ErrConflict); err != nil {
		return err
	}
	return wantBody(ctx, bucket, key, []byte("first"))
}

func checkConcurrentCreate(ctx context.Context, bucket objstate.Bucket, namespace string) error {
	const rounds, writers = 10, 16
	for round := range rounds {
		key := fmt.Sprintf("%s/%d", namespace, round)
		errs := make([]error, writers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range writers {
			wg.Go(func() {
				<-start
				errs[w] = bucket.Create(ctx, key, fmt.Appendf(nil, "writer %d", w))
			})
		}
		close(start)
		wg.Wait()

		winner := -1
		for w, err := range errs {
			switch {
			case err == nil && winner >= 0:
				return fmt.Errorf("round %d: writers %d and %d both succeeded", round, winner, w)
			case err == nil:
				winner = w
			case !errors.Is(err, hakoniwa.ErrConflict):
				return fmt.Errorf("round %d: writer %d: %w, want ErrConflict", round, w, err)
			}
		}
		if winner < 0 {
			return fmt.Errorf("round %d: no writer succeeded", round)
		}
		if err := wantBody(ctx, bucket, key, fmt.Appendf(nil, "writer %d", winner)); err != nil {
			return fmt.Errorf("round %d: %w", round, err)
		}
	}
	return nil
}

func checkReadAfterCreate(ctx context.Context, bucket objstate.Bucket, namespace string) error {
	for i := range 20 {
		key := fmt.Sprintf("%s/%02d", namespace, i)
		body := fmt.Appendf(nil, "body %d", i)
		// Looking first would populate a negative cache, if there is one.
		if _, err := bucket.Get(ctx, key); !errors.Is(err, hakoniwa.ErrNotFound) {
			return conformance.WantError("get before create", err, hakoniwa.ErrNotFound)
		}
		if err := bucket.Create(ctx, key, body); err != nil {
			return err
		}
		objects, err := bucket.List(ctx, namespace+"/")
		if err != nil {
			return err
		}
		if len(objects) != i+1 || objects[i].Key != key || objects[i].Size != int64(len(body)) {
			return fmt.Errorf("list right after creating %s does not reflect it: %+v", key, objects)
		}
		if err := wantBody(ctx, bucket, key, body); err != nil {
			return fmt.Errorf("right after create: %w", err)
		}
	}
	return nil
}

func checkMissingKey(ctx context.Context, bucket objstate.Bucket, namespace string) error {
	key := namespace + "/missing"
	_, getErr := bucket.Get(ctx, key)
	objects, listErr := bucket.List(ctx, namespace+"/")
	if len(objects) != 0 {
		listErr = fmt.Errorf("list of an unused namespace returned %d objects", len(objects))
	}
	return errors.Join(
		conformance.WantError("get", getErr, hakoniwa.ErrNotFound),
		listErr,
		bucket.Delete(ctx, key),
	)
}

func checkListComplete(ctx context.Context, bucket objstate.Bucket, namespace string) error {
	return conformance.CheckList(ctx, bucket, namespace, func(key string) error {
		return bucket.Create(ctx, key, []byte("x"))
	})
}

func checkListDirs(ctx context.Context, bucket objstate.Bucket, namespace string) error {
	for _, name := range []string{"s-b/state/1", "s-a/gens/1", "s-a/state/1", "s-file", "other/1"} {
		if err := bucket.Create(ctx, namespace+"/"+name, []byte("x")); err != nil {
			return err
		}
	}
	got, err := bucket.ListDirs(ctx, namespace+"/s-")
	if err != nil {
		return err
	}
	if want := []string{namespace + "/s-a/", namespace + "/s-b/"}; !slices.Equal(got, want) {
		return fmt.Errorf("ListDirs = %q, want %q", got, want)
	}
	return nil
}

func wantBody(ctx context.Context, bucket objstate.Bucket, key string, want []byte) error {
	got, err := bucket.Get(ctx, key)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("get %s = %q, want %q", key, got, want)
	}
	return nil
}
