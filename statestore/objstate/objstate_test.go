package objstate_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/fake"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

// The behavior on healthy storage is covered by internal/storetest; these
// tests cover rejected input and interrupted deletion.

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
		Archive:   hakoniwa.ArchiveInfo{Path: hakoniwa.ArchivePath(gen, opID), SHA256: strings.Repeat("0", 64), Bytes: 7},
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
		"invalid":         func(m *hakoniwa.Manifest) { m.Archive.SHA256 = "" },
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
