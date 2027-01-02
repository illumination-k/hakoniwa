package objstate_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/fake"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
	"github.com/illumination-k/hakoniwa/statestore/statetest"
)

func TestConformance(t *testing.T) { statetest.Run(t, objstate.New(newStore(t))) }

// The other tests cover what is specific to this implementation: rejected
// input, interrupted deletion and archives in the same bucket.

func newStore(t *testing.T) *fake.Store {
	t.Helper()
	store := fake.NewStore()
	t.Cleanup(store.Close)
	return store
}

const (
	incarnation = "0198c2a0-0000-7000-8000-000000000001"
	opID        = "op_0198c2a0-0000-7000-8000-000000000002"
	otherOpID   = "op_0198c2a0-0000-7000-8000-000000000003"
)

var createdAt = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)

func record(rev int64) *hakoniwa.SessionRecord {
	return &hakoniwa.SessionRecord{
		Rev: rev, Namespace: "acme", SessionID: "s1", Incarnation: incarnation,
		Phase: hakoniwa.PhaseActive, CreatedAt: createdAt, OpID: opID,
	}
}

func manifest(gen int64) *hakoniwa.Manifest {
	return &hakoniwa.Manifest{
		Namespace: "acme", SessionID: "s1", Incarnation: incarnation,
		Gen: gen, ParentGen: gen - 1, Epoch: 1, OpID: opID, Kind: hakoniwa.KindManual,
		Layers:    []hakoniwa.Layer{{Chunks: []hakoniwa.Chunk{{Path: hakoniwa.ChunkPath(gen, opID, 0), SHA256: strings.Repeat("0", 64), Bytes: 7}}}},
		CreatedAt: createdAt,
	}
}

func TestInvalidIDsNeverReachStorage(t *testing.T) {
	states := objstate.New(nil) // would panic when used
	ctx := t.Context()
	_, loadErr := states.LoadState(ctx, "acme", "../other")
	_, gensErr := states.ListGenerations(ctx, "acme/x", "s1")
	_, sessionsErr := states.ListSessions(ctx, "")
	for name, err := range map[string]error{
		"LoadState":        loadErr,
		"ListGenerations":  gensErr,
		"ListSessions":     sessionsErr,
		"AppendState":      states.AppendState(ctx, "acme", "a/b", record(1)),
		"CommitGeneration": states.CommitGeneration(ctx, "acme", "a/b", &hakoniwa.Manifest{}),
		"DeleteRevisions":  states.DeleteRevisions(ctx, "acme", "..", 1),
		"DeleteGeneration": states.DeleteGeneration(ctx, "acme", "", 1),
		"DeleteSession":    states.DeleteSession(ctx, "acme", ""),
	} {
		if !errors.Is(err, hakoniwa.ErrInvalidID) {
			t.Errorf("%s: error = %v, want ErrInvalidID", name, err)
		}
	}
}

func TestAppendStateRejectsBadRecords(t *testing.T) {
	store := newStore(t)
	states := objstate.New(store)
	tests := map[string]func(*hakoniwa.SessionRecord){
		"rev 0":           func(r *hakoniwa.SessionRecord) { r.Rev = 0 },
		"rev too large":   func(r *hakoniwa.SessionRecord) { r.Rev = 10_000_000_000 },
		"no op_id":        func(r *hakoniwa.SessionRecord) { r.OpID = "" },
		"other session":   func(r *hakoniwa.SessionRecord) { r.SessionID = "s2" },
		"other namespace": func(r *hakoniwa.SessionRecord) { r.Namespace = "other" },
	}
	for name, corrupt := range tests {
		rec := record(1)
		corrupt(rec)
		if err := states.AppendState(t.Context(), "acme", "s1", rec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if objects, err := store.List(t.Context(), ""); err != nil || len(objects) != 0 {
		t.Errorf("stored objects = %v, %v, want none", objects, err)
	}
}

func TestCommitGenerationRejectsBadManifests(t *testing.T) {
	store := newStore(t)
	states := objstate.New(store)
	tests := map[string]func(*hakoniwa.Manifest){
		"invalid":         func(m *hakoniwa.Manifest) { m.Layers = nil },
		"other session":   func(m *hakoniwa.Manifest) { m.SessionID = "s2" },
		"other namespace": func(m *hakoniwa.Manifest) { m.Namespace = "other" },
	}
	for name, corrupt := range tests {
		m := manifest(1)
		corrupt(m)
		if err := states.CommitGeneration(t.Context(), "acme", "s1", m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if objects, err := store.List(t.Context(), ""); err != nil || len(objects) != 0 {
		t.Errorf("stored objects = %v, %v, want none", objects, err)
	}
}

// What is stored may come from another version or may have been tampered with.
func TestReadsAreStrict(t *testing.T) {
	rec, m := record(2), manifest(2)
	rec.Format, m.Format = hakoniwa.StateFormat, hakoniwa.ManifestFormat
	documents := map[string]struct {
		path, number string
		document     any
		read         func(*objstate.Store) error
	}{
		"state record": {hakoniwa.StatePath(2), `"rev":2`, rec, func(s *objstate.Store) error {
			_, err := s.LoadState(t.Context(), "acme", "s1")
			return err
		}},
		"manifest": {hakoniwa.ManifestPath(2), `"gen":2`, m, func(s *objstate.Store) error {
			_, err := s.ListGenerations(t.Context(), "acme", "s1")
			return err
		}},
	}
	for name, doc := range documents {
		body, err := json.Marshal(doc.document)
		if err != nil {
			t.Fatal(err)
		}
		good := string(body)
		edit := func(from, to string) string {
			if strings.Count(good, from) != 1 {
				t.Fatalf("%s: %q is not in %s exactly once", name, from, good)
			}
			return strings.Replace(good, from, to, 1)
		}
		for problem, stored := range map[string]string{
			"":                good,
			"unknown format":  edit(`/v1"`, `/v9"`),
			"unknown field":   edit(doc.number, doc.number+`,"base_gen":1`),
			"duplicate field": edit(doc.number, doc.number+","+doc.number),
			"other case":      edit(`"op_id"`, `"OP_ID"`),
			"other number":    edit(doc.number, strings.Replace(doc.number, "2", "3", 1)),
			"missing number":  edit(doc.number+",", ""),
			"other session":   edit(`"s1"`, `"s2"`),
			"invalid":         edit(`"op_id":"`+opID, `"op_id":"op_1`),
			"trailing data":   good + "{}",
		} {
			store := newStore(t)
			if err := store.Create(t.Context(), hakoniwa.SessionPrefix("acme", "s1")+doc.path, []byte(stored)); err != nil {
				t.Fatal(err)
			}
			err := doc.read(objstate.New(store))
			if (err == nil) != (problem == "") || errors.Is(err, hakoniwa.ErrNotFound) {
				t.Errorf("%s, problem %q: error = %v", name, problem, err)
			}
		}
	}
}

// failingGet fails the first Get with err.
type failingGet struct {
	objstate.Bucket
	err error
}

func (f *failingGet) Get(ctx context.Context, key string) ([]byte, error) {
	if err := f.err; err != nil {
		f.err = nil
		return nil, err
	}
	return f.Bucket.Get(ctx, key)
}

// ErrConflict stops the Manager for good, so it must not be a guess.
func TestConflictIsOnlyReportedWhenKnown(t *testing.T) {
	store := newStore(t)
	for rev, writer := range map[int64]string{1: opID, 2: otherOpID} {
		rec := record(rev)
		rec.OpID = writer
		if err := objstate.New(store).AppendState(t.Context(), "acme", "s1", rec); err != nil {
			t.Fatal(err)
		}
	}
	for _, getErr := range []error{errInterrupted, hakoniwa.ErrNotFound} {
		for rev, want := range map[int64]error{1: nil, 2: hakoniwa.ErrConflict} {
			states := objstate.New(&failingGet{Bucket: store, err: getErr})
			err := states.AppendState(t.Context(), "acme", "s1", record(rev))
			if err == nil || errors.Is(err, hakoniwa.ErrConflict) || errors.Is(err, hakoniwa.ErrNotFound) {
				t.Errorf("rev %d, %v: error = %v, want an unknown outcome", rev, getErr, err)
			}
			if err := states.AppendState(t.Context(), "acme", "s1", record(rev)); !errors.Is(err, want) || want == nil && err != nil {
				t.Errorf("rev %d repeated: error = %v, want %v", rev, err, want)
			}
		}
	}
}

func TestListSessionsLeavesOutInvalidIDs(t *testing.T) {
	store := newStore(t)
	for _, id := range []string{"good", "-bad", "a..b", "with space"} {
		if err := store.Create(t.Context(), "acme/s-"+id+"/state/x", nil); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := objstate.New(store).ListSessions(t.Context(), "acme")
	if err != nil || len(ids) != 1 || ids[0] != "good" {
		t.Errorf("ListSessions = %q, %v, want only good", ids, err)
	}
}

func TestErrorsDoNotRevealSessionIDs(t *testing.T) {
	store := newStore(t)
	states := objstate.New(store)
	rec := record(1)
	rec.Namespace, rec.SessionID = "acme", "secret-a"
	mismatch := states.AppendState(t.Context(), "acme", "secret-b", rec)
	_, missing := states.LoadState(t.Context(), "acme", "secret-a")
	key := hakoniwa.SessionPrefix("acme", "secret-a") + hakoniwa.StatePath(1)
	if err := store.Create(t.Context(), key, []byte("{")); err != nil {
		t.Fatal(err)
	}
	_, damaged := states.LoadState(t.Context(), "acme", "secret-a")
	for _, err := range []error{mismatch, missing, damaged} {
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("error = %v, want one without the ID", err)
		}
	}
}

func TestInstance(t *testing.T) {
	store := newStore(t)
	states := objstate.New(store)
	if _, err := states.Instance(t.Context(), "not valid"); !errors.Is(err, hakoniwa.ErrInvalidArgument) {
		t.Errorf("malformed ID: error = %v", err)
	}
	first, err := states.Instance(t.Context(), "")
	if err != nil || first == "" {
		t.Fatalf("Instance = %q, %v", first, err)
	}
	for _, want := range []string{"", first} {
		if again, againErr := states.Instance(t.Context(), want); againErr != nil || again != first {
			t.Errorf("Instance(%q) = %q, %v, want %q", want, again, againErr, first)
		}
	}
	if _, err = states.Instance(t.Context(), "another"); !errors.Is(err, objstate.ErrWrongInstance) {
		t.Errorf("another ID: error = %v, want ErrWrongInstance", err)
	}
	if namespaces, err := states.ListNamespaces(t.Context()); err != nil || len(namespaces) != 0 {
		t.Errorf("namespaces = %q, %v, want none", namespaces, err)
	}
	if id, err := objstate.New(newStore(t)).Instance(t.Context(), "configured"); err != nil || id != "configured" {
		t.Errorf("Instance = %q, %v, want the configured one", id, err)
	}
	// Losing the race for the first creation means to take over the result.
	late := objstate.New(&failingGet{Bucket: store, err: hakoniwa.ErrNotFound})
	if id, err := late.Instance(t.Context(), ""); err != nil || id != first {
		t.Errorf("Instance = %q, %v, want %q", id, err, first)
	}
	failing := objstate.New(&failingGet{Bucket: store, err: errInterrupted})
	if _, err := failing.Instance(t.Context(), ""); !errors.Is(err, errInterrupted) {
		t.Errorf("unreadable: error = %v", err)
	}
}

type failingDelete struct {
	objstate.Bucket
	allowed int
}

var errInterrupted = errors.New("interrupted")

func (f *failingDelete) Delete(ctx context.Context, key string) error {
	if f.allowed == 0 {
		return errInterrupted
	}
	f.allowed--
	return f.Bucket.Delete(ctx, key)
}

// deleteLog records the order of deletions.
type deleteLog struct {
	objstate.Bucket
	keys []string
}

func (l *deleteLog) Delete(ctx context.Context, key string) error {
	l.keys = append(l.keys, key)
	return l.Bucket.Delete(ctx, key)
}

func TestDeletionOrder(t *testing.T) {
	ctx := t.Context()
	tests := map[string]struct {
		do   func(*objstate.Store) error
		want []string
	}{
		"DeleteRevisions": {
			func(s *objstate.Store) error { return s.DeleteRevisions(ctx, "acme", "s1", 3) },
			[]string{hakoniwa.StatePath(1), hakoniwa.StatePath(2)},
		},
		"DeleteRevisions of all": {
			func(s *objstate.Store) error { return s.DeleteRevisions(ctx, "acme", "s1", 100) },
			[]string{hakoniwa.StatePath(1), hakoniwa.StatePath(2)},
		},
		"DeleteGeneration": {
			func(s *objstate.Store) error { return s.DeleteGeneration(ctx, "acme", "s1", 1) },
			[]string{hakoniwa.ManifestPath(1)},
		},
		"DeleteSession": {
			func(s *objstate.Store) error { return s.DeleteSession(ctx, "acme", "s1") },
			[]string{
				hakoniwa.ManifestPath(1), hakoniwa.ManifestPath(2), hakoniwa.ManifestPath(3),
				hakoniwa.StatePath(1), hakoniwa.StatePath(2), hakoniwa.StatePath(3),
			},
		},
	}
	prefix := hakoniwa.SessionPrefix("acme", "s1")
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			log := &deleteLog{Bucket: newStore(t)}
			states := objstate.New(log)
			for n := int64(1); n <= 3; n++ {
				err := errors.Join(
					states.AppendState(ctx, "acme", "s1", record(n)),
					log.Create(ctx, prefix+hakoniwa.ChunkPath(n, opID, 0), []byte("archive")),
					states.CommitGeneration(ctx, "acme", "s1", manifest(n)),
				)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := tt.do(states); err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(log.keys))
			for i, key := range log.keys {
				got[i] = strings.TrimPrefix(key, prefix)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("deletion order = %q, want %q", got, tt.want)
			}
			// The archives are left to the caller.
			for n := int64(1); n <= 3; n++ {
				if _, err := log.Get(ctx, prefix+hakoniwa.ChunkPath(n, opID, 0)); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

func TestArchiveWithoutManifestIsNoGeneration(t *testing.T) {
	store := newStore(t)
	key := hakoniwa.SessionPrefix("acme", "s1") + hakoniwa.ChunkPath(99, opID, 0)
	if err := store.Create(t.Context(), key, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if got, err := objstate.New(store).ListGenerations(t.Context(), "acme", "s1"); err != nil || len(got) != 0 {
		t.Errorf("ListGenerations = %v, %v, want none", got, err)
	}
}

func TestInterruptedDeleteSessionKeepsLatestState(t *testing.T) {
	store := newStore(t)
	states := objstate.New(store)
	const revs = 3
	for rev := int64(1); rev <= revs; rev++ {
		if err := states.AppendState(t.Context(), "acme", "s1", record(rev)); err != nil {
			t.Fatal(err)
		}
	}
	interrupted := objstate.New(&failingDelete{Bucket: store, allowed: revs - 1})
	if err := interrupted.DeleteSession(t.Context(), "acme", "s1"); !errors.Is(err, errInterrupted) {
		t.Fatalf("error = %v, want errInterrupted", err)
	}
	rec, err := states.LoadState(t.Context(), "acme", "s1")
	if err != nil || rec.Rev != revs {
		t.Errorf("LoadState = %+v, %v, want rev %d", rec, err, revs)
	}
}

// Records are create-only, and nothing else is within reach.
func TestRecords(t *testing.T) {
	store := fake.NewStore()
	t.Cleanup(store.Close)
	states := objstate.New(store)
	const key = hakoniwa.InternalPrefix + "x/y.json"
	if _, err := states.GetRecord(t.Context(), key); !errors.Is(err, hakoniwa.ErrNotFound) {
		t.Errorf("error = %v, want ErrNotFound", err)
	}
	if err := states.CreateRecord(t.Context(), key, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := states.CreateRecord(t.Context(), key, []byte("second")); !errors.Is(err, hakoniwa.ErrConflict) {
		t.Errorf("error = %v, want ErrConflict", err)
	}
	if body, err := states.GetRecord(t.Context(), key); err != nil || string(body) != "first" {
		t.Errorf("record = %q, %v", body, err)
	}
	if namespaces, err := states.ListNamespaces(t.Context()); err != nil || len(namespaces) != 0 {
		t.Errorf("namespaces = %q, %v", namespaces, err)
	}
	if err := states.CreateRecord(t.Context(), "acme/s-x/state/0000000001.json", nil); !errors.Is(err, hakoniwa.ErrInvalidArgument) {
		t.Errorf("error = %v, want ErrInvalidArgument", err)
	}
	if _, err := states.GetRecord(t.Context(), "acme/s-x/state/0000000001.json"); !errors.Is(err, hakoniwa.ErrInvalidArgument) {
		t.Errorf("error = %v, want ErrInvalidArgument", err)
	}
}
