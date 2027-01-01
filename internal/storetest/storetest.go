// Package storetest is the conformance suite for storage backends. A backend
// that fails any case cannot uphold the checkpoint protocol.
package storetest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

// Store is a backend under test: one bucket seen through both interfaces.
type Store interface {
	hakoniwa.ObjectStore
	objstate.Bucket
}

// testCase checks one property. Cases return errors instead of failing a
// testing.T so that the suite's own tests can assert that a broken backend is
// caught. Each case has the namespace to itself.
type testCase struct {
	name  string
	check func(ctx context.Context, store Store, namespace string) error
}

// allCases returns the cases for stores that bind presigned uploads to their
// content.
func allCases() []testCase {
	return slices.Concat(bucketCases, presignCases, contentBindingCases, stateCases)
}

// unboundCases returns the cases for stores that cannot do that.
func unboundCases() []testCase {
	return slices.Concat(bucketCases, presignCases, createOnlyCases, stateCases)
}

// Run checks store against every case. It writes only under random
// namespaces and removes what it wrote, so a shared bucket is fine.
func Run(t *testing.T, store Store) {
	t.Helper()
	run(t, store, allCases())
}

// RunUnbound is Run for a store that by design cannot bind presigned uploads
// to their content. Those cases are reported as skipped with the reason, and
// the store must instead pass the cases for what remains: uploads only ever
// create, and Head reports the real size. Use it only for a limitation of the
// service itself, never for a case that merely fails.
func RunUnbound(t *testing.T, store Store, reason string) {
	t.Helper()
	for _, c := range contentBindingCases {
		t.Run(c.name, func(t *testing.T) { t.Skip("unsupported by design: " + reason) })
	}
	run(t, store, unboundCases())
}

func run(t *testing.T, store Store, cases []testCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if err := runCase(t, store, c); err != nil {
				t.Error(err)
			}
		})
	}
}

func runCase(t *testing.T, store Store, c testCase) error {
	t.Helper()
	namespace := "hktest-" + strings.ToLower(rand.Text()[:20])
	t.Cleanup(func() { removeAll(t, store, namespace+"/") })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	return c.check(ctx, store, namespace)
}

func removeAll(t *testing.T, store Store, prefix string) {
	t.Helper()
	// The test's own context is already canceled during cleanup.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	defer cancel()
	objects, err := store.List(ctx, prefix)
	if err != nil {
		t.Errorf("clean up %s: %v", prefix, err)
		return
	}
	err = forEachParallel(len(objects), func(i int) error { return store.Delete(ctx, objects[i].Key) })
	if err != nil {
		t.Errorf("clean up %s: %v", prefix, err)
	}
}

// forEachParallel calls f(0..n-1) from a bounded number of goroutines.
func forEachParallel(n int, f func(i int) error) error {
	const workers = 16
	indexes := make(chan int)
	results := make(chan error)
	for range workers {
		go func() {
			for i := range indexes {
				results <- f(i)
			}
		}()
	}
	go func() {
		defer close(indexes)
		for i := range n {
			indexes <- i
		}
	}()
	var errs []error
	for range n {
		if err := <-results; err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func wantError(what string, got, want error) error {
	if !errors.Is(got, want) {
		return fmt.Errorf("%s: error = %w, want %w", what, orNone(got), want)
	}
	return nil
}

func orNone(err error) error {
	if err == nil {
		return errors.New("none")
	}
	return err
}
