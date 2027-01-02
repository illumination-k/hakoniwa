// Package objstate implements hakoniwa.StateStore on object storage, without
// a database. Every write is the conditional creation of a new object, so the
// storage itself decides which of two competing writers wins.
package objstate

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/illumination-k/hakoniwa"
)

// Bucket is what objstate needs from object storage. Reads and lists must
// reflect completed writes immediately.
type Bucket interface {
	// Create stores body at key only if key does not exist, atomically.
	// Otherwise it returns hakoniwa.ErrConflict.
	Create(ctx context.Context, key string, body []byte) error
	// Get returns hakoniwa.ErrNotFound if key does not exist.
	Get(ctx context.Context, key string) ([]byte, error)
	// List returns every object under prefix in ascending key order.
	List(ctx context.Context, prefix string) ([]hakoniwa.ObjectInfo, error)
	// ListDirs returns, in ascending order, the distinct prefixes that extend
	// prefix up to and including the next "/".
	ListDirs(ctx context.Context, prefix string) ([]string, error)
	// Delete removes key. Deleting a missing key succeeds.
	Delete(ctx context.Context, key string) error
}

// Store is a hakoniwa.StateStore backed by a Bucket. Archives are expected in
// the same bucket, next to their manifests.
type Store struct {
	bucket Bucket
}

var _ hakoniwa.StateStore = (*Store)(nil)

// New returns a Store on bucket.
func New(bucket Bucket) *Store {
	return &Store{bucket: bucket}
}

var (
	statePattern    = regexp.MustCompile(`^state/([0-9]{10})\.json$`)
	manifestPattern = regexp.MustCompile(`^gens/([0-9]{10})\.json$`)
)

// LoadState implements hakoniwa.StateStore.
func (s *Store) LoadState(ctx context.Context, namespace, id string) (*hakoniwa.SessionRecord, error) {
	prefix, err := sessionPrefix(namespace, id)
	if err != nil {
		return nil, err
	}
	revs, err := s.numbers(ctx, prefix, "state/", statePattern)
	if err != nil {
		return nil, err
	}
	if len(revs) == 0 {
		return nil, fmt.Errorf("state record: %w", hakoniwa.ErrNotFound)
	}
	rev := slices.Max(revs)
	path := hakoniwa.StatePath(rev)
	var rec hakoniwa.SessionRecord
	if err := s.read(ctx, prefix, path, &rec); err != nil {
		return nil, err
	}
	if err := checkRecord(namespace, id, rev, &rec); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &rec, nil
}

// AppendState implements hakoniwa.StateStore.
func (s *Store) AppendState(ctx context.Context, namespace, id string, rec *hakoniwa.SessionRecord) error {
	prefix, err := sessionPrefix(namespace, id)
	if err != nil {
		return err
	}
	stamped := *rec
	stamped.Format = hakoniwa.StateFormat
	if err := checkRecord(namespace, id, rec.Rev, &stamped); err != nil {
		return fmt.Errorf("state record: %w", err)
	}
	return s.commit(ctx, prefix, hakoniwa.StatePath(rec.Rev), stamped, rec.OpID)
}

// DeleteRevisions implements hakoniwa.StateStore.
func (s *Store) DeleteRevisions(ctx context.Context, namespace, id string, beforeRev int64) error {
	prefix, err := sessionPrefix(namespace, id)
	if err != nil {
		return err
	}
	revs, err := s.numbers(ctx, prefix, "state/", statePattern)
	if err != nil {
		return err
	}
	for i, rev := range revs {
		if rev >= beforeRev || i == len(revs)-1 {
			break
		}
		if err := s.bucket.Delete(ctx, prefix+hakoniwa.StatePath(rev)); err != nil {
			return err
		}
	}
	return nil
}

// ListNamespaces implements hakoniwa.StateStore.
func (s *Store) ListNamespaces(ctx context.Context) ([]string, error) {
	dirs, err := s.bucket.ListDirs(ctx, "")
	if err != nil {
		return nil, err
	}
	namespaces := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		// The bucket may hold other things.
		if namespace := strings.TrimSuffix(dir, "/"); hakoniwa.ValidateNamespace(namespace) == nil {
			namespaces = append(namespaces, namespace)
		}
	}
	slices.Sort(namespaces)
	return namespaces, nil
}

// ListSessions implements hakoniwa.StateStore.
func (s *Store) ListSessions(ctx context.Context, namespace string) ([]string, error) {
	if err := hakoniwa.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	prefix := namespace + "/s-"
	dirs, err := s.bucket.ListDirs(ctx, prefix)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		// What has another name was not written by this package, and nothing could
		// be done with it.
		if id := strings.TrimSuffix(strings.TrimPrefix(dir, prefix), "/"); hakoniwa.ValidateSessionID(id) == nil {
			ids = append(ids, id)
		}
	}
	// Listing order includes the trailing "/", which sorts after "-" and ".".
	slices.Sort(ids)
	return ids, nil
}

// ListGenerations implements hakoniwa.StateStore.
func (s *Store) ListGenerations(ctx context.Context, namespace, id string) ([]*hakoniwa.Manifest, error) {
	prefix, err := sessionPrefix(namespace, id)
	if err != nil {
		return nil, err
	}
	gens, err := s.numbers(ctx, prefix, "gens/", manifestPattern)
	if err != nil {
		return nil, err
	}
	manifests := make([]*hakoniwa.Manifest, 0, len(gens))
	for _, gen := range gens {
		m, err := s.readManifest(ctx, namespace, id, gen)
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, m)
	}
	return manifests, nil
}

// CommitGeneration implements hakoniwa.StateStore.
func (s *Store) CommitGeneration(ctx context.Context, namespace, id string, m *hakoniwa.Manifest) error {
	prefix, err := sessionPrefix(namespace, id)
	if err != nil {
		return err
	}
	stamped := *m
	stamped.Format = hakoniwa.ManifestFormat
	if err := checkManifest(namespace, id, m.Gen, &stamped); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	return s.commit(ctx, prefix, hakoniwa.ManifestPath(m.Gen), stamped, m.OpID)
}

// DeleteGeneration implements hakoniwa.StateStore.
func (s *Store) DeleteGeneration(ctx context.Context, namespace, id string, gen int64) error {
	prefix, err := sessionPrefix(namespace, id)
	if err != nil {
		return err
	}
	return s.bucket.Delete(ctx, prefix+hakoniwa.ManifestPath(gen))
}

// DeleteSession implements hakoniwa.StateStore.
func (s *Store) DeleteSession(ctx context.Context, namespace, id string) error {
	prefix, err := sessionPrefix(namespace, id)
	if err != nil {
		return err
	}
	objects, err := s.bucket.List(ctx, prefix)
	if err != nil {
		return err
	}
	// Manifests, then state records. Keys are zero-padded and listed in order,
	// so the latest state record is the very last.
	for _, pattern := range []*regexp.Regexp{manifestPattern, statePattern} {
		for _, object := range objects {
			if !pattern.MatchString(object.Key[len(prefix):]) {
				continue
			}
			if err := s.bucket.Delete(ctx, object.Key); err != nil {
				return err
			}
		}
	}
	return nil
}

// commit creates the document at path. On conflict the existing document
// decides: the same op_id means an earlier attempt of this very write
// succeeded and only its response was lost. ErrConflict is only returned if the
// document is known to be someone else's, as it stops the Manager for good.
// While that is unknown, repeating the write finds out.
func (s *Store) commit(ctx context.Context, prefix, path string, document any, opID string) error {
	body, err := json.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	createErr := s.bucket.Create(ctx, prefix+path, body)
	if !errors.Is(createErr, hakoniwa.ErrConflict) {
		return createErr
	}
	existing, err := s.bucket.Get(ctx, prefix+path)
	if errors.Is(err, hakoniwa.ErrNotFound) {
		// Storage may also refuse while another creation is merely in progress.
		// The session itself does exist, so this is not an ErrNotFound.
		return fmt.Errorf("create %s: refused, but there is no such object", path)
	}
	if err != nil {
		return fmt.Errorf("create %s: find out who created it: %w", path, err)
	}
	var written struct {
		OpID string `json:"op_id"`
	}
	// What cannot be decoded was not written here.
	if json.Unmarshal(existing, &written) == nil && written.OpID == opID {
		return nil
	}
	return createErr
}

func (s *Store) readManifest(ctx context.Context, namespace, id string, gen int64) (*hakoniwa.Manifest, error) {
	path := hakoniwa.ManifestPath(gen)
	var m hakoniwa.Manifest
	if err := s.read(ctx, hakoniwa.SessionPrefix(namespace, id), path, &m); err != nil {
		return nil, err
	}
	if err := checkManifest(namespace, id, gen, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &m, nil
}

// read decodes strictly. In particular, a field that this version does not know
// is an error, because ignoring it could mean to misread the document.
func (s *Store) read(ctx context.Context, prefix, path string, document any) error {
	body, err := s.bucket.Get(ctx, prefix+path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, document, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

// numbers returns, ascending, the numbers of the objects in dir whose path
// matches pattern.
func (s *Store) numbers(ctx context.Context, prefix, dir string, pattern *regexp.Regexp) ([]int64, error) {
	objects, err := s.bucket.List(ctx, prefix+dir)
	if err != nil {
		return nil, err
	}
	var numbers []int64
	for _, object := range objects {
		path := strings.TrimPrefix(object.Key, prefix)
		match := pattern.FindStringSubmatch(path)
		if match == nil {
			continue
		}
		n, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	return numbers, nil
}

func sessionPrefix(namespace, id string) (string, error) {
	if err := hakoniwa.ValidateNamespace(namespace); err != nil {
		return "", err
	}
	if err := hakoniwa.ValidateSessionID(id); err != nil {
		return "", err
	}
	return hakoniwa.SessionPrefix(namespace, id), nil
}

// checkRecord and checkManifest tell whether a document is valid and belongs
// where it is stored. Writing anything else would be final.
func checkRecord(namespace, id string, rev int64, rec *hakoniwa.SessionRecord) error {
	if rec.Namespace != namespace || rec.SessionID != id || rec.Rev != rev {
		return errMisplaced
	}
	return rec.Validate()
}

func checkManifest(namespace, id string, gen int64, m *hakoniwa.Manifest) error {
	if m.Namespace != namespace || m.SessionID != id || m.Gen != gen {
		return errMisplaced
	}
	return m.Validate()
}

// errMisplaced does not name the IDs, as they are not for error messages.
var errMisplaced = errors.New("belongs to another session or number")
