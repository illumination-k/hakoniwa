// Package objecttest is the conformance suite for implementations of
// hakoniwa.ObjectStore. One that fails any case cannot uphold the checkpoint
// protocol.
package objecttest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/conformance"
)

// boundSuite is for stores that bind presigned uploads to their content,
// unboundSuite for those that cannot do that.
var (
	boundSuite   = newSuite(contentBindingCases)
	unboundSuite = newSuite(createOnlyCases)
)

func newSuite(uploadCases []conformance.Case[hakoniwa.ObjectStore]) conformance.Suite[hakoniwa.ObjectStore] {
	return conformance.Suite[hakoniwa.ObjectStore]{
		Cases: slices.Concat(objectCases, presignCases, uploadCases),
		Clean: conformance.DeleteObjects[hakoniwa.ObjectStore],
	}
}

// Run checks store against every case. It writes only under random
// namespaces and removes what it wrote, so a shared bucket is fine.
func Run(t *testing.T, store hakoniwa.ObjectStore) {
	t.Helper()
	boundSuite.Run(t, store)
}

// RunUnbound is Run for a store that by design cannot bind presigned uploads
// to their content. Those cases are reported as skipped with the reason, and
// the store must instead pass the cases for what remains: uploads only ever
// create, and Head reports the real size. Use it only for a limitation of the
// service itself, never for a case that merely fails.
func RunUnbound(t *testing.T, store hakoniwa.ObjectStore, reason string) {
	t.Helper()
	for _, c := range contentBindingCases {
		t.Run(c.Name, func(t *testing.T) { t.Skip("unsupported by design: " + reason) })
	}
	unboundSuite.Run(t, store)
}

var objectCases = []conformance.Case[hakoniwa.ObjectStore]{
	{Name: "object/read_after_upload", Check: checkReadAfterUpload},
	{Name: "object/missing_key", Check: checkMissingKey},
	{Name: "object/list_is_complete_and_sorted", Check: checkListComplete},
}

func checkReadAfterUpload(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
	for i := range 20 {
		key := fmt.Sprintf("%s/%02d", namespace, i)
		// Looking first would populate a negative cache, if there is one.
		if _, err := store.Head(ctx, key); !errors.Is(err, hakoniwa.ErrNotFound) {
			return conformance.WantError("head before upload", err, hakoniwa.ErrNotFound)
		}
		if err := putAnnounced(ctx, store, key); err != nil {
			return err
		}
		objects, err := store.List(ctx, namespace+"/")
		if err != nil {
			return err
		}
		if len(objects) != i+1 || objects[i].Key != key || objects[i].Size != int64(len(announced)) {
			return fmt.Errorf("list right after uploading %s does not reflect it: %+v", key, objects)
		}
		info, err := store.Head(ctx, key)
		if err != nil {
			return fmt.Errorf("right after upload: %w", err)
		}
		if info.Size != int64(len(announced)) || info.LastModified.IsZero() {
			return fmt.Errorf("head %s = %+v, want size %d and a modification time", key, info, len(announced))
		}
	}
	return nil
}

func checkMissingKey(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
	key := namespace + "/missing"
	_, headErr := store.Head(ctx, key)
	objects, listErr := store.List(ctx, namespace+"/")
	if len(objects) != 0 {
		listErr = fmt.Errorf("list of an unused namespace returned %d objects", len(objects))
	}
	return errors.Join(
		conformance.WantError("head", headErr, hakoniwa.ErrNotFound),
		listErr,
		store.Delete(ctx, key),
	)
}

func checkListComplete(ctx context.Context, store hakoniwa.ObjectStore, namespace string) error {
	return conformance.CheckList(ctx, store, namespace, func(key string) error {
		return putAnnounced(ctx, store, key)
	})
}
