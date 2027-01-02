package conformance

import (
	"context"
	"fmt"

	"github.com/illumination-k/hakoniwa"
)

// Objects is what hakoniwa.ObjectStore and objstate.Bucket have in common.
type Objects interface {
	List(ctx context.Context, prefix string) ([]hakoniwa.ObjectInfo, error)
	Delete(ctx context.Context, key string) error
}

// DeleteObjects deletes every object of a namespace.
func DeleteObjects[S Objects](ctx context.Context, store S, namespace string) error {
	objects, err := store.List(ctx, namespace+"/")
	if err != nil {
		return err
	}
	return ForEachParallel(len(objects), func(i int) error { return store.Delete(ctx, objects[i].Key) })
}

// CheckList makes sure that listings are complete and sorted. create makes an
// object with any content.
func CheckList(ctx context.Context, store Objects, namespace string, create func(key string) error) error {
	// One more than an S3 page. Azure pages are larger, but it may return
	// short pages at any time.
	const n = 1001
	err := ForEachParallel(n, func(i int) error {
		return create(fmt.Sprintf("%s/many/%010d", namespace, i))
	})
	if err != nil {
		return err
	}
	if err = create(namespace + "/many-not"); err != nil {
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
