package storetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/illumination-k/hakoniwa"
)

var bucketCases = []testCase{
	{"bucket/create_is_exclusive", checkCreateExclusive},
	{"bucket/concurrent_create_has_one_winner", checkConcurrentCreate},
	{"bucket/read_after_create", checkReadAfterCreate},
	{"bucket/missing_key", checkMissingKey},
	{"bucket/list_is_complete_and_sorted", checkListComplete},
	{"bucket/list_dirs", checkListDirs},
}

func checkCreateExclusive(ctx context.Context, store Store, namespace string) error {
	key := namespace + "/key"
	if err := store.Create(ctx, key, []byte("first")); err != nil {
		return err
	}
	if err := wantError("second create", store.Create(ctx, key, []byte("second")), hakoniwa.ErrConflict); err != nil {
		return err
	}
	return wantBody(ctx, store, key, []byte("first"))
}

func checkConcurrentCreate(ctx context.Context, store Store, namespace string) error {
	const rounds, writers = 10, 16
	for round := range rounds {
		key := fmt.Sprintf("%s/%d", namespace, round)
		errs := make([]error, writers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range writers {
			wg.Go(func() {
				<-start
				errs[w] = store.Create(ctx, key, fmt.Appendf(nil, "writer %d", w))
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
		if err := wantBody(ctx, store, key, fmt.Appendf(nil, "writer %d", winner)); err != nil {
			return fmt.Errorf("round %d: %w", round, err)
		}
	}
	return nil
}

func checkReadAfterCreate(ctx context.Context, store Store, namespace string) error {
	for i := range 20 {
		key := fmt.Sprintf("%s/%02d", namespace, i)
		body := fmt.Appendf(nil, "body %d", i)
		// Looking first would populate a negative cache, if there is one.
		if _, err := store.Get(ctx, key); !errors.Is(err, hakoniwa.ErrNotFound) {
			return wantError("get before create", err, hakoniwa.ErrNotFound)
		}
		if err := store.Create(ctx, key, body); err != nil {
			return err
		}
		objects, err := store.List(ctx, namespace+"/")
		if err != nil {
			return err
		}
		if len(objects) != i+1 || objects[i].Key != key || objects[i].Size != int64(len(body)) {
			return fmt.Errorf("list right after creating %s does not reflect it: %+v", key, objects)
		}
		info, err := store.Head(ctx, key)
		if err != nil {
			return fmt.Errorf("right after create: %w", err)
		}
		if info.Size != int64(len(body)) || info.LastModified.IsZero() {
			return fmt.Errorf("head %s = %+v, want size %d and a modification time", key, info, len(body))
		}
		if err := wantBody(ctx, store, key, body); err != nil {
			return fmt.Errorf("right after create: %w", err)
		}
	}
	return nil
}

func checkMissingKey(ctx context.Context, store Store, namespace string) error {
	key := namespace + "/missing"
	_, getErr := store.Get(ctx, key)
	_, headErr := store.Head(ctx, key)
	objects, listErr := store.List(ctx, namespace+"/")
	if len(objects) != 0 {
		listErr = fmt.Errorf("list of an unused namespace returned %d objects", len(objects))
	}
	return errors.Join(
		wantError("get", getErr, hakoniwa.ErrNotFound),
		wantError("head", headErr, hakoniwa.ErrNotFound),
		listErr,
		store.Delete(ctx, key),
	)
}

func checkListComplete(ctx context.Context, store Store, namespace string) error {
	// One more than an S3 page. Azure pages are larger, but it may return
	// short pages at any time.
	const n = 1001
	err := forEachParallel(n, func(i int) error {
		return store.Create(ctx, fmt.Sprintf("%s/many/%010d", namespace, i), []byte("x"))
	})
	if err != nil {
		return err
	}
	if err = store.Create(ctx, namespace+"/many-not", []byte("x")); err != nil {
		return err
	}
	objects, err := store.List(ctx, namespace+"/many/")
	if err != nil {
		return err
	}
	if len(objects) != n {
		return fmt.Errorf("list returned %d objects, want %d", len(objects), n)
	}
	for i, object := range objects {
		if want := fmt.Sprintf("%s/many/%010d", namespace, i); object.Key != want {
			return fmt.Errorf("object %d is %s, want %s", i, object.Key, want)
		}
	}
	return nil
}

func checkListDirs(ctx context.Context, store Store, namespace string) error {
	for _, name := range []string{"s-b/state/1", "s-a/gens/1", "s-a/state/1", "s-file", "other/1"} {
		if err := store.Create(ctx, namespace+"/"+name, []byte("x")); err != nil {
			return err
		}
	}
	got, err := store.ListDirs(ctx, namespace+"/s-")
	if err != nil {
		return err
	}
	if want := []string{namespace + "/s-a/", namespace + "/s-b/"}; !slices.Equal(got, want) {
		return fmt.Errorf("ListDirs = %q, want %q", got, want)
	}
	return nil
}

func wantBody(ctx context.Context, store Store, key string, want []byte) error {
	got, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("get %s = %q, want %q", key, got, want)
	}
	return nil
}
