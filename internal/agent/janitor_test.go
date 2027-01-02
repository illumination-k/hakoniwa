package agent_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agent"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
	"github.com/illumination-k/hakoniwa/internal/fake"
)

var (
	janitorCredentials = agentapi.Credentials{Token: "token", SessionKey: "hk-janitor-1", Epoch: 1}
	sharedDir          = agentapi.SharedDir{SessionKey: strings.Repeat("ab", 16), Incarnation: "inc1"}
)

type janitor struct {
	*agentapi.Client
	t        *testing.T
	url      string
	sessions string
	archives string
}

func newJanitor(t *testing.T) *janitor {
	t.Helper()
	j := &janitor{t: t, sessions: t.TempDir(), archives: t.TempDir()}
	served, err := agent.NewJanitor(agent.JanitorConfig{Credentials: janitorCredentials, SessionsDir: j.sessions, ArchiveDir: j.archives})
	must(t, err)
	server := httptest.NewServer(served.Handler())
	t.Cleanup(server.Close)
	j.url = server.URL
	j.Client = agentapi.NewClient(server.Client(), server.URL, janitorCredentials)
	return j
}

// path returns where the janitor has a file of sharedDir.
func (j *janitor) path(name string) string {
	return filepath.Join(j.sessions, sharedDir.SessionKey, sharedDir.Incarnation, "shared", name)
}

func (j *janitor) write(name, content string) {
	j.t.Helper()
	must(j.t, os.MkdirAll(filepath.Dir(j.path(name)), 0o700))
	must(j.t, os.WriteFile(j.path(name), []byte(content), 0o600))
}

func (j *janitor) staged() int {
	j.t.Helper()
	entries, err := os.ReadDir(j.archives)
	must(j.t, err)
	return len(entries)
}

func snapshotRequest() agentapi.SnapshotRequest {
	return agentapi.SnapshotRequest{SharedDir: sharedDir, MaxBytes: maxBytes, MaxFiles: maxFiles}
}

// What a session can do to its directory must neither stop a janitor nor lead it
// elsewhere. Permissions only matter to users other than root.
func TestJanitor(t *testing.T) {
	store := fake.NewStore()
	t.Cleanup(store.Close)
	j := newJanitor(t)
	outside := filepath.Join(t.TempDir(), "outside")
	must(t, os.WriteFile(outside, []byte("outside"), 0o400))
	neighbor := filepath.Join(j.sessions, sharedDir.SessionKey, "inc2", "shared", "file")
	must(t, os.MkdirAll(filepath.Dir(neighbor), 0o700))
	must(t, os.WriteFile(neighbor, []byte("neighbor"), 0o600))

	j.write("result", "content")
	j.write(".env", "SECRET=1")
	j.write(".ssh/id", "secret")
	j.write("closed/dir/file", "hidden")
	j.write("not-utf8-\xff/file", "x")
	must(t, os.Symlink(outside, j.path("link")))
	must(t, os.Symlink(filepath.Dir(outside), j.path("dirlink")))
	must(t, os.Chmod(j.path("closed/dir/file"), 0))
	must(t, os.Chmod(j.path("closed/dir"), 0))
	must(t, os.Chmod(j.path("closed"), 0))
	must(t, os.Chmod(j.path(""), 0))

	prepared, err := j.PrepareSnapshot(t.Context(), snapshotRequest())
	must(t, err)
	if prepared.Missing || prepared.FileCount != 5 || !slices.Equal(prepared.ExcludesApplied, []string{"secrets"}) {
		t.Errorf("prepared = %+v, want 5 files", prepared)
	}
	sum, err := hex.DecodeString(prepared.SHA256)
	must(t, err)
	presigned, err := store.PresignPut(t.Context(), "snapshot", sum, prepared.Bytes, time.Minute)
	must(t, err)
	upload := agentapi.SnapshotUploadRequest{SharedDir: sharedDir, URL: presigned.URL, Headers: presigned.SignedHeaders}
	other := upload
	other.Incarnation = "inc2"
	wantCode(t, "upload of another directory", j.UploadSnapshot(t.Context(), other), agentapi.CodeNotFound)
	must(t, j.UploadSnapshot(t.Context(), upload))
	must(t, j.DiscardSnapshot(t.Context()))
	must(t, j.DiscardSnapshot(t.Context()))
	if n := j.staged(); n != 0 {
		t.Errorf("%d archives are left", n)
	}
	wantCode(t, "upload after discard", j.UploadSnapshot(t.Context(), upload), agentapi.CodeNotFound)

	content, err := store.Get(t.Context(), "snapshot")
	must(t, err)
	if got := sha256.Sum256(content); hex.EncodeToString(got[:]) != prepared.SHA256 {
		t.Error("another SHA-256 was announced")
	}
	restored := t.TempDir()
	must(t, archive.Extract(t.Context(), bytes.NewReader(content), restored, archive.Options{Root: "shared"}))
	var names []string
	must(t, filepath.WalkDir(restored, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			rel, _ := filepath.Rel(restored, path)
			names = append(names, rel)
		}
		return err
	}))
	if want := []string{"closed/dir/file", "dirlink", "link", "not-utf8-\xff/file", "result"}; !slices.Equal(names, want) {
		t.Errorf("snapshot has %q, want %q", names, want)
	}
	// They can be read again, but not written to, which is in the way of cleaning up.
	for _, dir := range []string{"closed", "closed/dir"} {
		must(t, os.Chmod(filepath.Join(restored, dir), 0o700)) //nolint:gosec // a directory
	}

	for range 2 { // repeating it is safe
		must(t, j.ClearShared(t.Context(), sharedDir))
	}
	// The volume is mounted there.
	if entries, readErr := os.ReadDir(j.path("")); readErr != nil || len(entries) != 0 {
		t.Errorf("the directory has %v, %v", entries, readErr)
	}
	if got, readErr := os.ReadFile(neighbor); readErr != nil || string(got) != "neighbor" { //nolint:gosec // of this test
		t.Errorf("the next incarnation was touched: %q, %v", got, readErr)
	}
	info, err := os.Stat(outside)
	must(t, err)
	if info.Mode().Perm() != 0o400 {
		t.Errorf("the mode of a file outside is %s now", info.Mode())
	}
	must(t, os.RemoveAll(j.path("")))
	must(t, j.ClearShared(t.Context(), sharedDir))
	gone, err := j.PrepareSnapshot(t.Context(), snapshotRequest())
	must(t, err)
	if !gone.Missing {
		t.Errorf("prepared = %+v, want it to be missing", gone)
	}
}

func TestJanitorRefuses(t *testing.T) {
	j := newJanitor(t)
	j.write("file", strings.Repeat("x", 4096))
	small := snapshotRequest()
	small.MaxBytes = 1024
	_, err := j.PrepareSnapshot(t.Context(), small)
	wantCode(t, "too large", err, agentapi.CodeTooLarge)
	few := snapshotRequest()
	few.MaxFiles = 1
	j.write("second", "")
	_, err = j.PrepareSnapshot(t.Context(), few)
	wantCode(t, "too many files", err, agentapi.CodeTooLarge)
	if n := j.staged(); n != 0 {
		t.Errorf("%d archives are left", n)
	}
	_, err = j.PrepareSnapshot(t.Context(), agentapi.SnapshotRequest{SharedDir: sharedDir})
	wantCode(t, "no limits", err, agentapi.CodeBadRequest)

	for _, dir := range []agentapi.SharedDir{
		{},
		{SessionKey: sharedDir.SessionKey},
		{SessionKey: sharedDir.SessionKey, Incarnation: ".."},
		{SessionKey: sharedDir.SessionKey, Incarnation: "inc1/shared"},
		{SessionKey: "..", Incarnation: "inc1"},
	} {
		wantCode(t, "clear", j.ClearShared(t.Context(), dir), agentapi.CodeBadRequest)
	}
	unsigned := agentapi.NewClient(http.DefaultClient, j.url, agentapi.Credentials{Token: "other", SessionKey: "hk-janitor-1", Epoch: 1})
	wantCode(t, "unsigned", unsigned.ClearShared(t.Context(), sharedDir), agentapi.CodeUnauthorized)
	if _, err := os.Stat(j.path("file")); err != nil {
		t.Error(err)
	}
}
