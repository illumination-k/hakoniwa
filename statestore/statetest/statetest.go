// Package statetest is the conformance suite for implementations of
// hakoniwa.StateStore. One that fails any case cannot uphold the checkpoint
// protocol.
package statetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/conformance"
)

const (
	sessionID = "Thread-42"

	incarnation = "0198c2a0-0000-7000-8000-000000000001"
	opID        = "op_0198c2a0-0000-7000-8000-000000000002"
	otherOpID   = "op_0198c2a0-0000-7000-8000-000000000003"
)

var suite = conformance.Suite[hakoniwa.StateStore]{
	Clean: clean,
	Cases: []conformance.Case[hakoniwa.StateStore]{
		{Name: "state/latest_rev_wins", Check: checkLatestRev},
		{Name: "state/append_conflict_and_retry", Check: checkAppendConflict},
		{Name: "state/concurrent_append_has_one_winner", Check: checkConcurrentAppend},
		{Name: "state/commit_conflict_and_retry", Check: checkCommitConflict},
		{Name: "state/generations_round_trip", Check: checkGenerations},
		{Name: "state/list_sessions", Check: checkListSessions},
		{Name: "state/delete_revisions_keeps_latest", Check: checkDeleteRevisions},
		{Name: "state/delete_generation", Check: checkDeleteGeneration},
		{Name: "state/delete_session", Check: checkDeleteSession},
	},
}

// Run checks states against every case. It writes only under random
// namespaces and removes what it wrote, so a shared store is fine. Documents
// have to come back exactly as they were written, with times in UTC.
func Run(t *testing.T, states hakoniwa.StateStore) {
	t.Helper()
	suite.Run(t, states)
}

func clean(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	ids, err := states.ListSessions(ctx, namespace)
	if err != nil {
		return err
	}
	return conformance.ForEachParallel(len(ids), func(i int) error {
		return states.DeleteSession(ctx, namespace, ids[i])
	})
}

func checkLatestRev(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	_, err := states.LoadState(ctx, namespace, sessionID)
	if err = conformance.WantError("load unknown session", err, hakoniwa.ErrNotFound); err != nil {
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
	for rev := int64(1); rev <= 12; rev++ {
		if err = states.AppendState(ctx, namespace, neighbor, record(namespace, neighbor, rev, opID)); err != nil {
			return err
		}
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

func checkAppendConflict(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	appendRev1 := func(opID string) error {
		return states.AppendState(ctx, namespace, sessionID, record(namespace, sessionID, 1, opID))
	}
	return errors.Join(
		appendRev1(opID),
		appendRev1(opID), // the response was lost and the write is repeated
		conformance.WantError("append by another writer", appendRev1(otherOpID), hakoniwa.ErrConflict),
	)
}

func checkConcurrentAppend(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	const revs, writers = 10, 16
	for rev := int64(1); rev <= revs; rev++ {
		errs := make([]error, writers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range writers {
			wg.Go(func() {
				<-start
				errs[w] = states.AppendState(ctx, namespace, sessionID, record(namespace, sessionID, rev, writerOpID(w)))
			})
		}
		close(start)
		wg.Wait()

		winner := -1
		for w, err := range errs {
			switch {
			case err == nil && winner >= 0:
				return fmt.Errorf("rev %d: writers %d and %d both succeeded", rev, winner, w)
			case err == nil:
				winner = w
			case !errors.Is(err, hakoniwa.ErrConflict):
				return fmt.Errorf("rev %d: writer %d: %w, want ErrConflict", rev, w, err)
			}
		}
		if winner < 0 {
			return fmt.Errorf("rev %d: no writer succeeded", rev)
		}
		rec, err := states.LoadState(ctx, namespace, sessionID)
		if err != nil {
			return err
		}
		if rec.Rev != rev || rec.OpID != writerOpID(winner) {
			return fmt.Errorf("LoadState = rev %d of %s, want rev %d of %s", rec.Rev, rec.OpID, rev, writerOpID(winner))
		}
	}
	return nil
}

func writerOpID(writer int) string {
	return fmt.Sprintf("op_0198c2a0-0000-7000-8000-%012d", writer)
}

func checkCommitConflict(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	// Generations belong to a session, which a store may insist on.
	if err := states.AppendState(ctx, namespace, sessionID, record(namespace, sessionID, 1, opID)); err != nil {
		return err
	}
	commit := func(opID string) error {
		return states.CommitGeneration(ctx, namespace, sessionID, manifest(namespace, 1, opID))
	}
	return errors.Join(
		commit(opID),
		commit(opID),
		conformance.WantError("commit by another writer", commit(otherOpID), hakoniwa.ErrConflict),
	)
}

func checkGenerations(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	if err := states.AppendState(ctx, namespace, sessionID, record(namespace, sessionID, 1, opID)); err != nil {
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

func checkListSessions(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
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

func checkDeleteRevisions(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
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
	if err := states.DeleteRevisions(ctx, namespace, sessionID, 100); err != nil {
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

func checkDeleteGeneration(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	if err := createSession(ctx, states, namespace); err != nil {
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
	return nil
}

func checkDeleteSession(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	if err := createSession(ctx, states, namespace); err != nil {
		return err
	}
	for range 2 {
		if err := states.DeleteSession(ctx, namespace, sessionID); err != nil {
			return err
		}
	}
	generations, err := states.ListGenerations(ctx, namespace, sessionID)
	if err != nil {
		return err
	}
	if len(generations) != 0 {
		return fmt.Errorf("%d generations of the deleted session are left", len(generations))
	}
	ids, err := states.ListSessions(ctx, namespace)
	if err != nil {
		return err
	}
	if len(ids) != 0 {
		return fmt.Errorf("ListSessions = %q, want none", ids)
	}
	_, err = states.LoadState(ctx, namespace, sessionID)
	return conformance.WantError("load deleted session", err, hakoniwa.ErrNotFound)
}

// createSession writes a session with two state records and two generations.
func createSession(ctx context.Context, states hakoniwa.StateStore, namespace string) error {
	for n := int64(1); n <= 2; n++ {
		err := errors.Join(
			states.AppendState(ctx, namespace, sessionID, record(namespace, sessionID, n, opID)),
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
		Writer:      "statetest",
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
		Layers:      []hakoniwa.Layer{{Chunks: []hakoniwa.Chunk{{Path: hakoniwa.ChunkPath(gen, opID, 0), SHA256: strings.Repeat("0", 64), Bytes: 7}}}},
		Content:     hakoniwa.ManifestContent{Roots: []string{"workspace"}, FileCount: 1, ExcludesApplied: []string{"secrets"}},
		CreatedAt:   createdAt,
	}
}
