// Package conformance runs the cases of the public conformance suites:
// objectstore/objecttest, statestore/statetest and
// statestore/objstate/buckettest.
package conformance

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
)

// Suite has the cases for an implementation of S.
type Suite[S any] struct {
	Cases []Case[S]
	// Clean removes whatever a case left in its namespace.
	Clean func(ctx context.Context, store S, namespace string) error
}

// Case checks one property. Cases return errors instead of failing a
// testing.T so that the tests of a suite can assert that a broken
// implementation is caught. Each case has the namespace to itself.
type Case[S any] struct {
	Name  string
	Check func(ctx context.Context, store S, namespace string) error
}

// Run checks store against every case.
func (s Suite[S]) Run(t *testing.T, store S) {
	t.Helper()
	for _, c := range s.Cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			if err := s.check(t, store, c); err != nil {
				t.Error(err)
			}
		})
	}
}

// Failing returns the names of the cases that store does not pass.
func (s Suite[S]) Failing(t *testing.T, store S) []string {
	t.Helper()
	var names []string
	for _, c := range s.Cases {
		if err := s.check(t, store, c); err != nil {
			names = append(names, c.Name)
		}
	}
	return names
}

func (s Suite[S]) check(t *testing.T, store S, c Case[S]) error {
	t.Helper()
	namespace := "hktest-" + strings.ToLower(rand.Text()[:20])
	t.Cleanup(func() {
		// The test's own context is already canceled during cleanup.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()
		if err := s.Clean(ctx, store, namespace); err != nil {
			t.Errorf("clean up %s: %v", namespace, err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	return c.Check(ctx, store, namespace)
}

// ForEachParallel calls f(0..n-1) from a bounded number of goroutines.
func ForEachParallel(n int, f func(i int) error) error {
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

// OneWinner calls write(0..writers-1) at the same time. It returns which one
// succeeded, and an error unless all others got an ErrConflict.
func OneWinner(writers int, write func(w int) error) (winner int, err error) {
	errs := make([]error, writers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			<-start
			errs[w] = write(w)
		})
	}
	close(start)
	wg.Wait()

	winner = -1
	for w, err := range errs {
		switch {
		case err == nil && winner >= 0:
			return -1, fmt.Errorf("writers %d and %d both succeeded", winner, w)
		case err == nil:
			winner = w
		case !errors.Is(err, hakoniwa.ErrConflict):
			return -1, fmt.Errorf("writer %d: %w, want ErrConflict", w, err)
		}
	}
	if winner < 0 {
		return -1, errors.New("no writer succeeded")
	}
	return winner, nil
}

// WantError returns an error unless got is want.
func WantError(what string, got, want error) error {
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
