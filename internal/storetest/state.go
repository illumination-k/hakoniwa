package storetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

const (
	sessionID = "Thread-42"

	incarnation = "0198c2a0-0000-7000-8000-000000000001"
	opID        = "op_0198c2a0-0000-7000-8000-000000000002"
	otherOpID   = "op_0198c2a0-0000-7000-8000-000000000003"
)

var stateCases = []testCase{
	{"state/latest_rev_wins", checkLatestRev},
	{"state/append_conflict_and_retry", checkAppendConflict},
	{"state/commit_conflict_and_retry", checkCommitConflict},
	{"state/generations_round_trip", checkGenerations},
	{"state/list_sessions", checkListSessions},
	{"state/delete_revisions_keeps_latest", checkDeleteRevisions},
	{"state/delete_generation_keeps_archive", checkDeleteGeneration},
	{"state/delete_session_keeps_archives", checkDeleteSession},
}

func checkLatestRev(ctx context.Context, store Store, namespace string) error {
	states := objstate.New(store)
	_, err := states.LoadState(ctx, namespace, sessionID)
	if err = wantError("load unknown session", err, hakoniwa.ErrNotFound); err != nil {
		return err
	}
	// 9 to 10 is where unpadded names would sort wrongly.
	var last *hakoniwa.SessionRecord
	for rev := int64(1); rev <= 11; rev++ {
		last = record(namespace, sessionID, rev, opID)
		if err = states.AppendState(ctx, namespace, sessionID, last); err != nil {
			return err
		}
	}
	// A session whose ID extends this one must not leak in.
	neighbor := sessionID + "-2"
	if err = states.AppendState(ctx, namespace, neighbor, record(namespace, neighbor, 12, opID)); err != nil {
		return err
	}
	got, err := states.LoadState(ctx, namespace, sessionID)
	if err != nil {
		return err
	}
	last.Format = hakoniwa.StateFormat
	if !reflect.DeepEqual(got, last) {
		return fmt.Errorf("LoadState = %+v, want %+v", got, last)
	}
	return nil
}

func checkAppendConflict(ctx context.Context, store Store, namespace string) error {
	states := objstate.New(store)
	appendRev1 := func(opID string) error {
		return states.AppendState(ctx, namespace, sessionID, record(namespace, sessionID, 1, opID))
	}
	return errors.Join(
		appendRev1(opID),
		appendRev1(opID), // the response was lost and the write is repeated
		wantError("append by another writer", appendRev1(otherOpID), hakoniwa.ErrConflict),
	)
}

func checkCommitConflict(ctx context.Context, store Store, namespace string) error {
	states := objstate.New(store)
	commit := func(opID string) error {
		return states.CommitGeneration(ctx, namespace, sessionID, manifest(namespace, 1, opID))
	}
	return errors.Join(
		commit(opID),
		commit(opID),
		wantError("commit by another writer", commit(otherOpID), hakoniwa.ErrConflict),
	)
}

func checkGenerations(ctx context.Context, store Store, namespace string) error {
	states := objstate.New(store)
	// An archive without a manifest is not a generation.
	if err := store.Create(ctx, hakoniwa.SessionPrefix(namespace, sessionID)+hakoniwa.ArchivePath(99, opID), []byte("x")); err != nil {
		return err
	}
	var want []*hakoniwa.Manifest
	for _, gen := range []int64{1, 2, 10} {
		m := manifest(namespace, gen, opID)
		if err := states.CommitGeneration(ctx, namespace, sessionID, m); err != nil {
			return err
		}
		m.Format = hakoniwa.ManifestFormat
		want = append(want, m)
	}
	got, err := states.ListGenerations(ctx, namespace, sessionID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("ListGenerations returned %d manifests that differ from the %d committed", len(got), len(want))
	}
	return nil
}

func checkListSessions(ctx context.Context, store Store, namespace string) error {
	states := objstate.New(store)
	// "a-b" sorts before "a/" in key order but after "a" as an ID.
	want := []string{"B", "a", "a-b", "a.b", "b"}
	for _, id := range slices.Backward(want) {
		for rev := int64(1); rev <= 2; rev++ {
			if err := states.AppendState(ctx, namespace, id, record(namespace, id, rev, opID)); err != nil {
				return err
			}
		}
	}
	got, err := states.ListSessions(ctx, namespace)
	if err != nil {
		return err
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("ListSessions = %q, want %q", got, want)
	}
	// Other namespaces may be in use at the same time.
	namespaces, err := states.ListNamespaces(ctx)
	if err != nil {
		return err
	}
	if !slices.Contains(namespaces, namespace) || !slices.IsSorted(namespaces) {
		return fmt.Errorf("ListNamespaces = %q, want %q among them", namespaces, namespace)
	}
	return nil
}

func checkDeleteRevisions(ctx context.Context, store Store, namespace string) error {
	log := &deleteLog{Bucket: store}
	states := objstate.New(log)
	if err := states.DeleteRevisions(ctx, namespace, sessionID, 5); err != nil {
		return fmt.Errorf("unknown session: %w", err)
	}
	for rev := int64(1); rev <= 4; rev++ {
		if err := states.AppendState(ctx, namespace, sessionID, record(namespace, sessionID, rev, opID)); err != nil {
			return err
		}
	}
	if err := states.DeleteRevisions(ctx, namespace, sessionID, 3); err != nil {
		return err
	}
	if err := log.want(namespace, hakoniwa.StatePath(1), hakoniwa.StatePath(2)); err != nil {
		return err
	}
	if err := states.DeleteRevisions(ctx, namespace, sessionID, 100); err != nil {
		return err
	}
	if err := log.want(namespace, hakoniwa.StatePath(1), hakoniwa.StatePath(2), hakoniwa.StatePath(3)); err != nil {
		return err
	}
	rec, err := states.LoadState(ctx, namespace, sessionID)
	if err != nil {
		return err
	}
	if rec.Rev != 4 {
		return fmt.Errorf("latest rev = %d, want 4", rec.Rev)
	}
	return nil
}

func checkDeleteGeneration(ctx context.Context, store Store, namespace string) error {
	states := objstate.New(store)
	if err := createSession(ctx, store, states, namespace); err != nil {
		return err
	}
	for range 2 { // the second call finds nothing and must succeed
		if err := states.DeleteGeneration(ctx, namespace, sessionID, 1); err != nil {
			return err
		}
	}
	rest, err := states.ListGenerations(ctx, namespace, sessionID)
	if err != nil {
		return err
	}
	if len(rest) != 1 || rest[0].Gen != 2 {
		return fmt.Errorf("remaining generations = %+v, want only 2", rest)
	}
	_, err = store.Head(ctx, hakoniwa.SessionPrefix(namespace, sessionID)+hakoniwa.ArchivePath(1, opID))
	if err != nil {
		return fmt.Errorf("the archive must be left to the caller: %w", err)
	}
	return nil
}

func checkDeleteSession(ctx context.Context, store Store, namespace string) error {
	log := &deleteLog{Bucket: store}
	states := objstate.New(log)
	if err := createSession(ctx, store, states, namespace); err != nil {
		return err
	}
	for range 2 {
		if err := states.DeleteSession(ctx, namespace, sessionID); err != nil {
			return err
		}
	}
	err := log.want(namespace,
		hakoniwa.ManifestPath(1), hakoniwa.ManifestPath(2),
		hakoniwa.StatePath(1), hakoniwa.StatePath(2))
	if err != nil {
		return err
	}
	for gen := int64(1); gen <= 2; gen++ {
		if _, err = store.Head(ctx, hakoniwa.SessionPrefix(namespace, sessionID)+hakoniwa.ArchivePath(gen, opID)); err != nil {
			return fmt.Errorf("the archives must be left to the caller: %w", err)
		}
	}
	_, err = states.LoadState(ctx, namespace, sessionID)
	return wantError("load deleted session", err, hakoniwa.ErrNotFound)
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

func (l *deleteLog) want(namespace string, paths ...string) error {
	prefix := hakoniwa.SessionPrefix(namespace, sessionID)
	got := make([]string, len(l.keys))
	for i, key := range l.keys {
		got[i] = strings.TrimPrefix(key, prefix)
	}
	if !slices.Equal(got, paths) {
		return fmt.Errorf("deletion order = %q, want %q", got, paths)
	}
	return nil
}

// createSession writes a session with two state records and two generations.
func createSession(ctx context.Context, store Store, states *objstate.Store, namespace string) error {
	for n := int64(1); n <= 2; n++ {
		archive := hakoniwa.SessionPrefix(namespace, sessionID) + hakoniwa.ArchivePath(n, opID)
		err := errors.Join(
			states.AppendState(ctx, namespace, sessionID, record(namespace, sessionID, n, opID)),
			store.Create(ctx, archive, []byte("archive")),
			states.CommitGeneration(ctx, namespace, sessionID, manifest(namespace, n, opID)),
		)
		if err != nil {
			return err
		}
	}
	return nil
}

var createdAt = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)

func record(namespace, id string, rev int64, opID string) *hakoniwa.SessionRecord {
	clean := true
	return &hakoniwa.SessionRecord{
		Rev:         rev,
		Namespace:   namespace,
		SessionID:   id,
		Incarnation: incarnation,
		Phase:       hakoniwa.PhaseSuspended,
		Reason:      "idle",
		Clean:       &clean,
		EpochIssued: 3,
		EpochActive: 2,
		HeadBase:    hakoniwa.HeadBase{Gen: 3, MaxGen: 7},
		Spec:        hakoniwa.SessionSpec{Template: "default", Env: map[string]string{"LANG": "C.UTF-8"}},
		Labels:      map[string]string{"team": "x"},
		CreatedAt:   createdAt,
		SuspendedAt: &createdAt,
		OpID:        opID,
		Writer:      "storetest",
	}
}

func manifest(namespace string, gen int64, opID string) *hakoniwa.Manifest {
	return &hakoniwa.Manifest{
		Namespace:   namespace,
		SessionID:   sessionID,
		Incarnation: incarnation,
		Gen:         gen,
		ParentGen:   gen - 1,
		Epoch:       1,
		OpID:        opID,
		Kind:        hakoniwa.KindManual,
		Archive:     hakoniwa.ArchiveInfo{Path: hakoniwa.ArchivePath(gen, opID), SHA256: strings.Repeat("0", 64), Bytes: 7},
		Content:     hakoniwa.ManifestContent{Roots: []string{"workspace"}, FileCount: 1, ExcludesApplied: []string{"secrets"}},
		CreatedAt:   createdAt,
	}
}
