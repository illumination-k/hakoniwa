package archive_test

import (
	"context"
	"os"

	"pgregory.net/rapid"
)

// testTB is what test helpers need. *testing.T is one. In a property a helper
// must get the one of wrap instead: failing the *testing.T would end the test
// before rapid can minimize the failure and tell how to reproduce it.
type testTB interface {
	rapid.TB
	Cleanup(f func())
	Context() context.Context
	TempDir() string
}

type wrapped struct{ *rapid.T }

// wrap adds to a *rapid.T what it lacks.
func wrap(t *rapid.T) testTB { return wrapped{t} }

// TempDir returns a new directory that is deleted after this check, not only at
// the end of the test.
func (w wrapped) TempDir() string {
	w.Helper()
	dir, err := os.MkdirTemp("", "archive-test-")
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
