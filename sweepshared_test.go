package hakoniwa_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/proptest"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

const (
	pendingPrefix  = "_hakoniwa/pending-sweeps/"
	snapshotPrefix = "_hakoniwa/shared-snapshots/"
)

func newSharedEnv(t proptest.TB, config hakoniwa.SharedConfig) *env {
	t.Helper()
	e := newEnv(t)
	e.runtime.SharedDir = t.TempDir()
	e.shared = &config
	e.restart()
	return e
}

// sharedFile returns where the volume has a file of a session.
func (e *env) sharedFile(s *hakoniwa.Session, name string) string {
	return filepath.Join(e.runtime.SharedDir, s.SharedSubPath, name)
}

func (e *env) share(s *hakoniwa.Session, name, content string) {
	e.t.Helper()
	must(e.t, os.WriteFile(e.sharedFile(s, name), []byte(content), 0o600))
}

func (e *env) hasShared(s *hakoniwa.Session, name string) bool {
	_, err := os.Lstat(e.sharedFile(s, name))
	return err == nil
}

func (e *env) destroy(retain time.Duration) {
	e.t.Helper()
	must(e.t, e.Destroy(e.t.Context(), ns, id, retain))
}

// leave creates a session with a file and a secret and destroys it at once.
func (e *env) leave() *hakoniwa.Session {
	e.t.Helper()
	s := e.create()
	e.share(s, "result", "content")
	e.share(s, ".env", "SECRET=1")
	e.destroy(0)
	return s
}

func snapshotKey(s *hakoniwa.Session) string {
	return snapshotPrefix + ns + "/" + hakoniwa.SessionKey(ns, id) + "/" + s.Incarnation
}

// wantSwept checks that the directory is empty and the snapshot has its file, but
// not the secret.
func (e *env) wantSwept(s *hakoniwa.Session) {
	e.t.Helper()
	if entries, err := os.ReadDir(e.sharedFile(s, "")); err != nil || len(entries) != 0 {
		e.t.Errorf("the directory has %v, %v", entries, err)
	}
	if n := e.objects(pendingPrefix); n != 0 {
		e.t.Errorf("%d pending objects are left", n)
	}
	e.wantSnapshot(s)
	e.wantJanitors(0)
}

// archiveKey returns which archive the metadata names.
func (e *env) archiveKey(s *hakoniwa.Session) string {
	e.t.Helper()
	document, err := e.store.Get(e.t.Context(), snapshotKey(s)+".json")
	must(e.t, err)
	var metadata struct {
		OpID        string `json:"op_id"`
		ArchivePath string `json:"archive_path"`
	}
	must(e.t, json.Unmarshal(document, &metadata))
	if metadata.OpID == "" || metadata.ArchivePath != snapshotKey(s)+"-"+metadata.OpID+".tar.zst" {
		e.t.Fatalf("metadata = %+v", metadata)
	}
	return metadata.ArchivePath
}

// wantSnapshot checks that the snapshot is complete, without the secret.
func (e *env) wantSnapshot(s *hakoniwa.Session) {
	e.t.Helper()
	content, err := e.store.Get(e.t.Context(), e.archiveKey(s))
	must(e.t, err)
	dir, err := os.MkdirTemp("", "snapshot")
	must(e.t, err)
	defer func() { _ = os.RemoveAll(dir) }()
	must(e.t, archive.Extract(e.t.Context(), bytes.NewReader(content), dir, archive.Options{Root: "shared"}))
	entries, err := os.ReadDir(dir)
	must(e.t, err)
	if len(entries) != 1 || entries[0].Name() != "result" {
		e.t.Errorf("the snapshot has %v, want only the result", entries)
	}
	document, err := e.store.Get(e.t.Context(), snapshotKey(s)+".json")
	must(e.t, err)
	var metadata struct {
		SessionID   string `json:"session_id"`
		Incarnation string
		SHA256      string
		Bytes       int64
		FileCount   int64  `json:"file_count"`
		CreatedBy   string `json:"created_by"`
	}
	must(e.t, json.Unmarshal(document, &metadata))
	info, err := e.store.Head(e.t.Context(), e.archiveKey(s))
	must(e.t, err)
	if metadata.SessionID != id || metadata.Incarnation != s.Incarnation || metadata.SHA256 != fmt.Sprintf("%x", info.SHA256) ||
		metadata.Bytes != info.Size || metadata.FileCount != 1 || metadata.CreatedBy != "janitor" {
		e.t.Errorf("metadata = %+v", metadata)
	}
}

func (e *env) wantUntouched(s *hakoniwa.Session) {
	e.t.Helper()
	if !e.hasShared(s, "result") || !e.hasShared(s, ".env") {
		e.t.Error("the directory was touched")
	}
}

func (e *env) wantJanitors(want int) {
	e.t.Helper()
	refs, err := e.runtime.ListJanitors(e.t.Context())
	must(e.t, err)
	if len(refs) != want {
		e.t.Errorf("there are %d janitors, want %d", len(refs), want)
	}
}

func (f *faults) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.trace)
}

func TestSharedSubPath(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	s := e.create()
	if want := "sessions/" + hakoniwa.SessionKey(ns, id) + "/" + s.Incarnation + "/shared"; s.SharedSubPath != want || e.get().SharedSubPath != want {
		t.Errorf("subPath = %q, then %q, want %q", s.SharedSubPath, e.get().SharedSubPath, want)
	}
	if s := newEnv(t).create(); s.SharedSubPath != "" {
		t.Errorf("subPath = %q without a shared volume", s.SharedSubPath)
	}
}

// Only what belongs to an incarnation that is gone is swept.
func TestSweepOnlyWhatIsGone(t *testing.T) {
	t.Parallel()
	t.Run("no record", func(t *testing.T) {
		t.Parallel()
		e := newSharedEnv(t, hakoniwa.SharedConfig{})
		s := e.leave()
		e.wantUntouched(s)
		e.SweepShared(t.Context())
		e.wantSwept(s)
	})
	t.Run("another incarnation", func(t *testing.T) {
		t.Parallel()
		e := newSharedEnv(t, hakoniwa.SharedConfig{})
		old := e.leave()
		s := e.create()
		if e.hasShared(s, "result") {
			t.Error("the next incarnation has the old files")
		}
		e.share(s, "result", "new")
		e.share(s, ".env", "")
		e.SweepShared(t.Context())
		e.wantSwept(old)
		e.wantUntouched(s)
	})
	t.Run("the same incarnation", func(t *testing.T) {
		t.Parallel()
		e := newSharedEnv(t, hakoniwa.SharedConfig{})
		s := e.create()
		e.share(s, "result", "content")
		e.share(s, ".env", "")
		untouched := func() {
			t.Helper()
			e.SweepShared(t.Context())
			e.wantUntouched(s)
			if slices.Contains(e.faults.calls(), callJanitor) || e.objects(pendingPrefix) != 1 {
				t.Errorf("calls = %q, %d pending objects", e.faults.calls(), e.objects(pendingPrefix))
			}
		}
		e.destroy(time.Hour)
		untouched()
		r, err := e.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{Reattach: true})
		must(t, err)
		if r.Session.SharedSubPath != s.SharedSubPath {
			t.Errorf("subPath = %q after reattaching, want %q", r.Session.SharedSubPath, s.SharedSubPath)
		}
		untouched()
		// Once the retention time is over, it is like any other.
		e.destroy(time.Hour)
		e.advance(2 * time.Hour)
		e.Collect(t.Context())
		e.SweepShared(t.Context())
		e.wantSwept(s)
	})
}

// A crash right after the end was recorded must not leave an unknown directory.
func TestPendingSweepIsRecordedFirst(t *testing.T) {
	t.Parallel()
	for _, retain := range []time.Duration{0, time.Hour} {
		e := newSharedEnv(t, hakoniwa.SharedConfig{})
		s := e.create()
		e.faults.fail(callRecord, false)
		wantErr(t, e.Destroy(t.Context(), ns, id, retain), errInjected)
		if got := e.get().State; got != hakoniwa.StateReady || slices.Contains(e.faults.calls(), callEnd) {
			t.Errorf("state = %s without the record", got)
		}
		ended := false
		e.faults.hook(callEnd, func() {
			ended = true
			body, err := e.store.Get(t.Context(), pendingPrefix+ns+"/"+hakoniwa.SessionKey(ns, id)+"/"+s.Incarnation+".json")
			if err != nil {
				t.Errorf("the end is recorded first: %v", err)
			}
			var pending struct {
				Namespace, Incarnation string
				SessionID              string    `json:"session_id"`
				SessionKey             string    `json:"session_key"`
				CreatedAt              time.Time `json:"created_at"`
			}
			if err := json.Unmarshal(body, &pending); err != nil || pending.Namespace != ns || pending.SessionID != id ||
				pending.SessionKey != hakoniwa.SessionKey(ns, id) || pending.Incarnation != s.Incarnation || pending.CreatedAt.IsZero() {
				t.Errorf("record = %s, %v", body, err)
			}
		})
		e.destroy(retain)
		if !ended {
			t.Error("the end was not recorded")
		}
	}
	e := newEnv(t)
	e.create()
	e.destroy(time.Hour)
	if n := e.objects("_hakoniwa/"); n != 0 {
		t.Errorf("%d records without a shared volume", n)
	}
}

func TestSweepOrder(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	s := e.leave()
	before := len(e.faults.calls())
	e.SweepShared(t.Context())
	e.wantSwept(s)
	got := slices.DeleteFunc(e.faults.calls()[before:], func(call string) bool { return call == callGet || call == callList || call == callAgent })
	want := []string{
		callJanitor, callPrepare, callPresignPut, callUpload, callHead, callRecord, "janitor /discard",
		callHead, callClear, callDeleteChunk, callDelete,
	}
	if !slices.Equal(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
}

// Whatever fails, nothing is cleared before its snapshot is safe, and the next
// round completes the work.
func TestSweepAfterFault(t *testing.T) {
	t.Parallel()
	for _, call := range []string{callPrepare, callPresignPut, callUpload, callHead, callRecord, callClear} {
		for _, lost := range []bool{false, true} {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/lost=%t/restart=%t", call, lost, restart), func(t *testing.T) {
					t.Parallel()
					e := newSharedEnv(t, hakoniwa.SharedConfig{})
					s := e.leave()
					e.faults.fail(call, lost)
					before := len(e.faults.calls())
					e.SweepShared(t.Context())
					if e.faults.pending() {
						t.Fatal("the fault was not hit")
					}
					if call != callClear {
						if slices.Contains(e.faults.calls()[before:], callClear) {
							t.Error("cleared after a failure")
						}
						e.wantUntouched(s)
					}
					if n := e.objects(pendingPrefix); n != 2 {
						t.Errorf("%d pending objects, want the record and one failure", n)
					}
					e.wantJanitors(0)
					if restart {
						e.restart()
					}
					e.SweepShared(t.Context())
					e.wantSwept(s)
				})
			}
		}
	}
}

// Only the pending record is left to delete then.
func TestSweepAfterFailedForgetting(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	s := e.leave()
	e.faults.fail(callDeleteChunk, false)
	e.SweepShared(t.Context())
	e.wantSnapshot(s)
	if n := e.objects(pendingPrefix); n != 2 {
		t.Errorf("%d pending objects, want the record and one failure", n)
	}
	e.SweepShared(t.Context())
	e.wantSwept(s)
}

// A new leader sweeps the same directory while the old one, which does not know
// yet that it is not the leader any more, is in the middle of it.
func TestSnapshotOfAnotherWriterStays(t *testing.T) {
	t.Parallel()
	for _, call := range []string{callPresignPut, callRecord} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			e := newSharedEnv(t, hakoniwa.SharedConfig{})
			s := e.leave()
			old := e.Manager
			committed, before := "", 0
			e.faults.hook(call, func() {
				e.faults.hook("", nil)
				e.restart()
				e.SweepShared(t.Context())
				e.wantSwept(s)
				committed, before = e.archiveKey(s), len(e.faults.calls())
			})
			old.SweepShared(t.Context())
			if committed == "" {
				t.Fatal("the other writer did not run")
			}
			e.wantSnapshot(s)
			if got := e.archiveKey(s); got != committed {
				t.Errorf("the snapshot is %s now, not %s", got, committed)
			}
			if calls := e.faults.calls()[before:]; slices.Contains(calls, callDeleteChunk) || slices.Contains(calls, callClear) {
				t.Errorf("the old leader deleted something: %q", calls)
			}
			if call != callRecord {
				return
			}
			// It noticed, and leaves everything to the new one.
			_, err := old.Get(t.Context(), ns, id)
			wantErr(t, err, hakoniwa.ErrFenced)
			e.wantSwept(s)
		})
	}
}

// A conflict with its own write does not stop the Manager.
func TestRepeatedSnapshotRecord(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	s := e.leave()
	e.faults.repeat.Store(true)
	e.SweepShared(t.Context())
	e.wantSwept(s)
	e.create()
}

// Metadata of something else must not lead to deleting the directory.
func TestWrongMetadataStopsTheSweep(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"format", "namespace", "session_id", "session_key", "incarnation", "archive_path"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			e := newSharedEnv(t, hakoniwa.SharedConfig{})
			s := e.leave()
			e.faults.fail(callClear, false)
			e.SweepShared(t.Context())
			key := snapshotKey(s) + ".json"
			document, err := e.store.Get(t.Context(), key)
			must(t, err)
			var metadata map[string]any
			must(t, json.Unmarshal(document, &metadata))
			metadata[field] = "other"
			changed, err := json.Marshal(metadata)
			must(t, err)
			must(t, e.store.Delete(t.Context(), key))
			must(t, e.store.Create(t.Context(), key, changed))
			before := len(e.faults.calls())
			e.SweepShared(t.Context())
			e.wantUntouched(s)
			if slices.Contains(e.faults.calls()[before:], callHead) {
				t.Error("the metadata was accepted")
			}
		})
	}
}

// What is left after an interrupted deletion must not replace the snapshot.
func TestSnapshotIsNotReplaced(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	s := e.leave()
	e.faults.fail(callClear, false)
	e.SweepShared(t.Context())
	must(t, os.Remove(e.sharedFile(s, "result")))
	before := len(e.faults.calls())
	e.SweepShared(t.Context())
	e.wantSwept(s)
	if slices.Contains(e.faults.calls()[before:], callPrepare) {
		t.Error("another snapshot was made")
	}
}

// Metadata alone is not enough to delete anything.
func TestMissingSnapshotStopsTheSweep(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	s := e.leave()
	e.faults.fail(callClear, false)
	e.SweepShared(t.Context())
	must(t, e.store.Delete(t.Context(), e.archiveKey(s)))
	e.SweepShared(t.Context())
	e.wantUntouched(s)
}

func TestSweepIsGivenUp(t *testing.T) {
	t.Parallel()
	t.Run("after too many failures", func(t *testing.T) {
		t.Parallel()
		e := newSharedEnv(t, hakoniwa.SharedConfig{MaxAttempts: 3})
		s := e.leave()
		for range 3 {
			e.faults.fail(callUpload, false)
			e.SweepShared(t.Context())
			if e.faults.pending() {
				t.Fatal("given up too early")
			}
		}
		e.wantDead(s)
		// Deleting the failures is how to have it tried again.
		objects, err := e.store.List(t.Context(), pendingPrefix)
		must(t, err)
		for _, object := range objects[1:] {
			must(t, e.store.Delete(t.Context(), object.Key))
		}
		e.SweepShared(t.Context())
		e.wantSwept(s)
	})
	t.Run("at once if too large", func(t *testing.T) {
		t.Parallel()
		e := newSharedEnv(t, hakoniwa.SharedConfig{SnapshotBytes: 512})
		s := e.leave()
		e.SweepShared(t.Context())
		e.wantDead(s)
	})
}

// wantDead checks that no janitor tries again.
func (e *env) wantDead(s *hakoniwa.Session) {
	e.t.Helper()
	if n := e.objects(s.Incarnation + "/dead-letter.json"); n != 1 {
		e.t.Errorf("%d dead letters", n)
	}
	before := len(e.faults.calls())
	e.SweepShared(e.t.Context())
	if slices.Contains(e.faults.calls()[before:], callJanitor) {
		e.t.Error("tried again")
	}
	e.wantUntouched(s)
}

// A failure that is not about one directory does not count against any.
func TestJanitorThatDoesNotStart(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{MaxAttempts: 1})
	s := e.leave()
	e.faults.fail(callJanitor, true)
	e.SweepShared(t.Context())
	if n := e.objects(pendingPrefix); n != 1 {
		t.Errorf("%d pending objects, want only the record", n)
	}
	// It was running nevertheless.
	e.wantJanitors(0)
	e.SweepShared(t.Context())
	e.wantSwept(s)
}

// Neither does an I/O error of the volume, however often it happens.
func TestVolumeErrorsDoNotCount(t *testing.T) {
	t.Parallel()
	for _, call := range []string{callPrepare, callClear} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			e := newSharedEnv(t, hakoniwa.SharedConfig{MaxAttempts: 2})
			first := e.leave()
			second := e.leave()
			e.faults.broken.Store(call)
			for range 5 {
				e.SweepShared(t.Context())
			}
			if n := e.objects(pendingPrefix); n != 2 {
				t.Errorf("%d pending objects, want only the two records", n)
			}
			for _, s := range []*hakoniwa.Session{first, second} {
				e.wantUntouched(s)
			}
			// One janitor per round, which goes on after the first directory.
			if n := len(e.faults.swept); n != 5 {
				t.Errorf("%d janitors, want 5", n)
			}
			e.faults.broken.Store("")
			e.SweepShared(t.Context())
			for _, s := range []*hakoniwa.Session{first, second} {
				e.wantSwept(s)
			}
		})
	}
}

// A janitor gets the directories that are due and no others, and not too many.
func TestJanitorsGetWhatIsDue(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	const directories = 51 // one more than a janitor gets
	want := make([]string, 0, directories)
	for range directories {
		want = append(want, e.leave().SharedSubPath)
	}
	s := e.create()
	e.destroy(time.Hour) // recorded, but not due
	e.SweepShared(t.Context())
	if n := e.objects(pendingPrefix); n != 1 {
		t.Errorf("%d pending objects, want that of the retained session", n)
	}
	if len(e.faults.swept) != 2 || len(e.faults.swept[0]) != 50 {
		t.Fatalf("directories per janitor = %q", e.faults.swept)
	}
	got := slices.Concat(e.faults.swept...)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) || slices.Contains(got, s.SharedSubPath) {
		t.Errorf("janitors got %q, want %q", got, want)
	}
}

// A Pod that is being deleted can still write for a moment.
func TestSweepWaitsForTheSandbox(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	s := e.leave()
	ref, err := e.runtime.CreateSandbox(t.Context(), hakoniwa.SandboxSpec{
		Namespace: ns, SessionKey: hakoniwa.SessionKey(ns, id), Incarnation: s.Incarnation, Epoch: 1, Token: "x",
	})
	must(t, err)
	e.SweepShared(t.Context())
	e.wantUntouched(s)
	if slices.Contains(e.faults.calls(), callJanitor) {
		t.Error("a janitor was started")
	}
	must(t, e.runtime.DeleteSandbox(t.Context(), ref))
	e.SweepShared(t.Context())
	e.wantSwept(s)
}

func TestLeftoverJanitorIsReclaimed(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	_, err := e.runtime.CreateJanitor(t.Context(), hakoniwa.JanitorSpec{Namespace: ns, Name: hakoniwa.JanitorName(ns), Epoch: 1, Token: "x"})
	must(t, err)
	e.Sweep(t.Context())
	e.wantJanitors(0)

	// But not one that is at work.
	s := e.leave()
	e.faults.hook(callUpload, func() {
		e.Sweep(t.Context())
		e.wantJanitors(1)
	})
	e.SweepShared(t.Context())
	e.wantSwept(s)
}

// Another writer may have a janitor of the same name by now.
func TestJanitorOfAnotherWriterStays(t *testing.T) {
	t.Parallel()
	for _, call := range []string{callJanitor, callUpload} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			e := newSharedEnv(t, hakoniwa.SharedConfig{})
			s := e.leave()
			var other *hakoniwa.SandboxRef
			e.faults.hook(call, func() {
				refs, err := e.runtime.ListJanitors(t.Context())
				must(t, err)
				for _, ref := range refs {
					must(t, e.runtime.DeleteSandbox(t.Context(), ref))
				}
				other, err = e.runtime.CreateJanitor(t.Context(), hakoniwa.JanitorSpec{Namespace: ns, Name: hakoniwa.JanitorName(ns), Epoch: 1, Token: "x"})
				must(t, err)
			})
			e.SweepShared(t.Context())
			e.wantUntouched(s)
			refs, err := e.runtime.ListJanitors(t.Context())
			must(t, err)
			if len(refs) != 1 || refs[0].UID != other.UID {
				t.Errorf("janitors = %+v, want that of the other writer", refs)
			}
		})
	}
}

// The token is derived from the name, which stays the same, and the epoch.
func TestJanitorEpochsAreUnique(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	seen := map[int64]bool{}
	e.faults.hook(callUpload, func() {
		refs, err := e.runtime.ListJanitors(t.Context())
		must(t, err)
		for _, ref := range refs {
			seen[ref.Epoch] = true
		}
	})
	for range 3 {
		e.leave()
		e.SweepShared(t.Context())
	}
	if len(seen) != 3 {
		t.Errorf("epochs = %v, want 3", seen)
	}
}

// Archives without metadata go after a day, and all others with their metadata.
// None of this needs the shared volume.
func TestSnapshotsExpire(t *testing.T) {
	t.Parallel()
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			t.Parallel()
			testSnapshotsExpire(t, shared)
		})
	}
}

func testSnapshotsExpire(t *testing.T, shared bool) {
	const day = 24 * time.Hour
	e := newSharedEnv(t, hakoniwa.SharedConfig{})
	s := e.leave()
	e.SweepShared(t.Context())
	e.wantSwept(s)
	e.leave()
	pending := e.objects(pendingPrefix)
	e.retention = 3 * day
	if !shared {
		e.shared = nil
	}
	e.restart()
	before := len(e.faults.calls())
	orphan := snapshotPrefix + ns + "/" + hakoniwa.SessionKey(ns, "x") + "/inc1-op_1.tar.zst"
	must(t, e.store.Create(t.Context(), orphan, []byte("x")))
	must(t, e.store.Create(t.Context(), snapshotKey(s)+"-op_1.tar.zst", []byte("x")))
	e.advance(day - time.Minute)
	e.Collect(t.Context())
	if n := e.objects(snapshotPrefix); n != 4 {
		t.Fatalf("%d objects after less than a day, want 4", n)
	}
	e.advance(2 * time.Minute)
	e.Collect(t.Context())
	if e.objects(orphan) != 0 {
		t.Error("the archive without metadata stays")
	}
	e.advance(2*day - 2*time.Minute)
	e.Collect(t.Context())
	if n := e.objects(snapshotKey(s)); n != 3 {
		t.Fatalf("%d objects before the end of the retention time, want 3", n)
	}
	e.advance(2 * time.Minute)
	// The metadata goes first, and as long as it exists the archive stays.
	e.faults.fail(callDeleteChunk, false)
	e.Collect(t.Context())
	if e.objects(snapshotKey(s)) != 3 {
		t.Error("the archive was deleted before its metadata")
	}
	archives := -1
	e.faults.hook(callDeleteChunk, func() {
		if archives < 0 {
			archives = e.objects(snapshotKey(s) + "-")
			if e.objects(snapshotKey(s)+".json") != 1 {
				t.Error("the metadata is gone already")
			}
		} else if e.objects(snapshotKey(s)+".json") != 0 {
			t.Error("the archive goes first")
		}
	})
	e.Collect(t.Context())
	if n := e.objects(snapshotPrefix); n != 0 || archives != 2 {
		t.Errorf("%d objects are left", n)
	}
	if e.objects(pendingPrefix) != pending || slices.Contains(e.faults.calls()[before:], callJanitor) {
		t.Error("collecting did more than that")
	}
}

// Without an interval there are no janitors, but snapshots still expire.
func TestSweepIntervalOfZero(t *testing.T) {
	t.Parallel()
	for _, interval := range []time.Duration{0, time.Hour} {
		e := newSharedEnv(t, hakoniwa.SharedConfig{SweepInterval: interval})
		s := e.leave()
		old := snapshotPrefix + ns + "/" + hakoniwa.SessionKey(ns, "x") + "/inc1.json"
		must(t, e.store.Create(t.Context(), old, []byte("{}")))
		e.advance(31 * 24 * time.Hour)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- e.Run(ctx) }()
		e.waitFor("the collection", func() bool { return e.objects(old) == 0 })
		if interval > 0 {
			e.waitFor("the sweep", func() bool { return e.objects(pendingPrefix) == 0 })
		} else {
			time.Sleep(100 * time.Millisecond)
		}
		cancel()
		must(t, <-done)
		if started := slices.Contains(e.faults.calls(), callJanitor); started != (interval > 0) || e.hasShared(s, "result") == started {
			t.Errorf("interval %s: janitor started: %t", interval, started)
		}
	}
}

// One janitor per namespace, and no more than configured at once.
func TestSweepInParallel(t *testing.T) {
	t.Parallel()
	e := newSharedEnv(t, hakoniwa.SharedConfig{Parallel: 2})
	for i := range 5 {
		for _, id := range []string{"a", "b"} {
			namespace := fmt.Sprintf("ns-%d", i)
			_, err := e.Ensure(t.Context(), namespace, id, hakoniwa.EnsureRequest{})
			must(t, err)
			must(t, e.Destroy(t.Context(), namespace, id, 0))
		}
	}
	most := make(chan int, 20)
	e.faults.hook(callClear, func() {
		refs, _ := e.runtime.ListJanitors(t.Context())
		most <- len(refs)
	})
	e.SweepShared(t.Context())
	close(most)
	n := 0
	for count := range most {
		if n++; count > 2 {
			t.Errorf("%d janitors at once", count)
		}
	}
	if n != 10 || e.objects(pendingPrefix) != 0 {
		t.Errorf("%d directories were cleared, %d are pending", n, e.objects(pendingPrefix))
	}
	if n := strings.Count(strings.Join(e.faults.calls(), "\n"), callJanitor); n != 5 {
		t.Errorf("%d janitors, want one per namespace", n)
	}
}

func TestSharedConfigIsChecked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	config := hakoniwa.Config{
		States: objstate.New(e.store), Objects: e.store, Runtime: e.runtime,
		Secret: bytes.Repeat([]byte("s"), 32), Writer: "test", Shared: &hakoniwa.SharedConfig{},
	}
	_, err := hakoniwa.New(config)
	must(t, err)
	for name, change := range map[string]func(*hakoniwa.Config){
		"negative":  func(c *hakoniwa.Config) { c.Shared = &hakoniwa.SharedConfig{Parallel: -1} },
		"retention": func(c *hakoniwa.Config) { c.SnapshotRetention = -1 },
		"states":    func(c *hakoniwa.Config) { c.States = struct{ hakoniwa.StateStore }{c.States} },
		"runtime":   func(c *hakoniwa.Config) { c.Runtime = struct{ hakoniwa.Runtime }{c.Runtime} },
	} {
		changed := config
		change(&changed)
		if _, err := hakoniwa.New(changed); !errors.Is(err, hakoniwa.ErrInvalidArgument) {
			t.Errorf("%s: error = %v, want ErrInvalidArgument", name, err)
		}
	}
}
