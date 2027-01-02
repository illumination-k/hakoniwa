// Package proptest lets helpers written for *testing.T also serve property
// tests with rapid. It is for tests only.
package proptest

import (
	"context"
	"flag"
	"os"
	"strconv"

	"pgregory.net/rapid"
)

// TB is what test helpers need. *testing.T is one. In a property a helper must
// get the one of Wrap instead: failing the *testing.T would end the test before
// rapid can minimize the failure and tell how to reproduce it.
type TB interface {
	rapid.TB
	Cleanup(f func())
	Context() context.Context
	TempDir() string
}

type wrapped struct{ *rapid.T }

// Wrap adds to a *rapid.T what it lacks.
func Wrap(t *rapid.T) TB { return wrapped{t} }

// TempDir returns a new directory that is deleted after this check, not only at
// the end of the test.
func (w wrapped) TempDir() string {
	w.Helper()
	dir, err := os.MkdirTemp("", "hk-proptest-")
	if err != nil {
		w.Fatal(err)
	}
	w.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			w.Error(err)
		}
	})
	return dir
}

// SetChecks sets how many checks the properties of a test binary do. Call it in
// an init function: -rapid.checks and RAPID_CHECKS, unless empty, still win.
func SetChecks(n int) {
	if os.Getenv("RAPID_CHECKS") != "" {
		return
	}
	if err := flag.Set("rapid.checks", strconv.Itoa(n)); err != nil {
		panic(err)
	}
}
