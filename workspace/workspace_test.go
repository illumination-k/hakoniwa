package workspace_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/illumination-k/hakoniwa/workspace"
)

var limits = workspace.Limits{MaxBytes: 10 << 20, MaxFiles: 1000}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: error = %v, want %v", what, err, want)
	}
}

// space is a Workspace whose Quiesce can be made to fail.
type space struct {
	*workspace.Workspace
	config  workspace.Config
	problem error
}

func newSpace(t *testing.T) *space {
	t.Helper()
	s := &space{}
	s.config = workspace.Config{
		Dir: t.TempDir(), StagingDir: t.TempDir(), ChunkBytes: 100, Patterns: []string{".env"},
		Quiesce: func(context.Context) error { return s.problem },
	}
	var err error
	s.Workspace, err = workspace.New(s.config)
	must(t, err)
	return s
}

func (s *space) write(t *testing.T, name, content string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(s.config.Dir, name), []byte(content), 0o600))
}

func (s *space) prepare(t *testing.T, id, base string) *workspace.Prepared {
	t.Helper()
	p, err := s.Prepare(t.Context(), id, base, limits)
	must(t, err)
	return p
}

func (s *space) wantFiles(t *testing.T, want ...string) {
	t.Helper()
	wantNames(t, s.config.Dir, want...)
}

func (s *space) wantStaged(t *testing.T, want int) {
	t.Helper()
	entries, err := os.ReadDir(s.config.StagingDir)
	must(t, err)
	if len(entries) != want || s.Staging() != (want > 0) {
		t.Errorf("there are %d staged layers, Staging = %t, want %d", len(entries), s.Staging(), want)
	}
}

func wantNames(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, want) {
		t.Errorf("files = %v, want %v", names, want)
	}
}

// storage is object storage that refuses to overwrite.
type storage struct {
	url string

	mu      sync.Mutex
	objects map[string][]byte
}

func newStorage(t *testing.T) *storage {
	t.Helper()
	s := &storage{objects: map[string][]byte{}}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	s.url = server.URL
	return s
}

func (s *storage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	content, found := s.objects[r.URL.Path]
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
	case r.Method == http.MethodPut && (found || r.Header.Get("X-Signed") != "yes"):
		http.Error(w, "refused", http.StatusForbidden)
	case r.Method == http.MethodPut:
		s.objects[r.URL.Path] = body
	case !found:
		http.NotFound(w, r)
	default:
		_, _ = w.Write(content)
	}
}

func (s *storage) chunkURL(key string, i int) string { return fmt.Sprintf("%s/%s.%d", s.url, key, i) }

func (s *storage) targets(key string, p *workspace.Prepared) []workspace.Target {
	targets := make([]workspace.Target, len(p.Chunks))
	for i := range targets {
		targets[i] = workspace.Target{URL: s.chunkURL(key, i), Headers: http.Header{"X-Signed": {"yes"}}}
	}
	return targets
}

func (s *storage) layer(key string, p *workspace.Prepared) workspace.Layer {
	var layer workspace.Layer
	for i, chunk := range p.Chunks {
		layer.Chunks = append(layer.Chunks, workspace.Source{URL: s.chunkURL(key, i), Chunk: chunk})
	}
	return layer
}

// save takes a snapshot and returns its layers, given those of its base.
func (s *space) save(t *testing.T, store *storage, id, base string, layers []workspace.Layer) []workspace.Layer {
	t.Helper()
	p := s.prepare(t, id, base)
	must(t, s.Upload(t.Context(), id, store.targets(id, p)))
	must(t, s.Discard(id))
	return append(slices.Clone(layers[:p.Keep]), store.layer(id, p))
}

func TestSnapshotsBuildOnTheirBase(t *testing.T) {
	t.Parallel()
	s, store := newSpace(t), newStorage(t)
	if p := s.prepare(t, "empty", ""); !p.Unchanged {
		t.Errorf("prepared %+v for an empty directory", p)
	}
	s.wantStaged(t, 0)
	// Large enough for small changes to go into a layer of their own.
	s.write(t, "large", strings.Repeat("x", 3<<20))
	s.write(t, ".env", "secret")
	first := s.save(t, store, "1", "", nil)
	if p := s.prepare(t, "2", "1"); !p.Unchanged {
		t.Errorf("prepared %+v without changes", p)
	}

	s.write(t, "a", "a")
	if p := s.prepare(t, "3", "1"); p.Keep != 1 || p.FileCount != 2 { // which nobody keeps
		t.Errorf("prepared %+v, want a second layer", p)
	}
	must(t, s.Discard("3"))
	s.write(t, "b", "b")
	second := s.save(t, store, "4", "1", first)
	if len(second) != 2 {
		t.Fatalf("there are %d layers, want 2", len(second))
	}
	if p := s.prepare(t, "5", "unknown"); p.Unchanged || p.Keep != 0 {
		t.Errorf("prepared %+v for an unknown base, want everything", p)
	}

	target := newSpace(t)
	target.write(t, "stale", "")
	must(t, target.Restore(t.Context(), "4", second, limits))
	target.wantFiles(t, "a", "b", "large")
	if p := target.prepare(t, "6", "4"); !p.Unchanged {
		t.Errorf("prepared %+v right after a restore", p)
	}
	target.write(t, "c", "c")
	if p := target.prepare(t, "7", "4"); p.Unchanged || p.Keep != 1 {
		t.Errorf("prepared %+v after a restore, want what changed", p)
	}
	must(t, target.Restore(t.Context(), "1", first, limits))
	target.wantFiles(t, "large")
}

func TestUseExcludesEverythingElse(t *testing.T) {
	t.Parallel()
	s := newSpace(t)
	s.write(t, "file", "")
	s.prepare(t, "1", "")
	s.wantStaged(t, 1)
	release, err := s.Use("writing")
	must(t, err)
	s.wantStaged(t, 0)
	_, err = s.Use("more")
	wantErr(t, "use", err, workspace.ErrBusy)
	if err != nil && err.Error() != "writing is in progress" {
		t.Errorf("error = %q, want it to tell what is in progress", err)
	}
	_, err = s.Prepare(t.Context(), "2", "", limits)
	wantErr(t, "prepare", err, workspace.ErrBusy)
	wantErr(t, "restore", s.Restore(t.Context(), "1", make([]workspace.Layer, 1), limits), workspace.ErrBusy)
	s.wantFiles(t, "file")
	release()

	s.problem = errors.New("stuck")
	_, err = s.Prepare(t.Context(), "2", "", limits)
	wantErr(t, "prepare", err, workspace.ErrNotQuiescent)
	wantErr(t, "prepare", err, s.problem)
	wantErr(t, "restore", s.Restore(t.Context(), "1", make([]workspace.Layer, 1), limits), workspace.ErrNotQuiescent)
	s.wantFiles(t, "file")
	s.problem = nil
	s.prepare(t, "2", "")
}

func TestUploadGoesOnAfterFailure(t *testing.T) {
	t.Parallel()
	s, store := newSpace(t), newStorage(t)
	s.write(t, "file", "content")
	p := s.prepare(t, "1", "")
	if len(p.Chunks) < 2 {
		t.Fatalf("there are %d chunks, too few for this test", len(p.Chunks))
	}
	if again := s.prepare(t, "1", ""); again != p {
		t.Error("a repeated Prepare made another layer")
	}
	targets := store.targets("1", p)
	wantErr(t, "another snapshot", s.Upload(t.Context(), "2", targets), workspace.ErrNotPrepared)
	wantErr(t, "too few targets", s.Upload(t.Context(), "1", targets[1:]), workspace.ErrInvalidArgument)
	for what, tt := range map[string]struct {
		url  string
		want error
	}{
		"malformed":   {"hunter2", workspace.ErrInvalidArgument},
		"unreachable": {"http://127.0.0.1:1/?signature=hunter2", workspace.ErrStorage},
		"refused":     {store.url + "/?signature=hunter2", workspace.ErrStorage},
	} {
		broken := slices.Clone(targets)
		broken[len(broken)-1] = workspace.Target{URL: tt.url}
		err := s.Upload(t.Context(), "1", broken)
		wantErr(t, what, err, tt.want)
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error reveals the presigned URL: %v", what, err)
		}
	}
	for range 2 {
		must(t, s.Upload(t.Context(), "1", targets))
	}
	for range 2 {
		must(t, s.Discard("1"))
	}
	s.wantStaged(t, 0)
	wantErr(t, "discarded", s.Upload(t.Context(), "1", targets), workspace.ErrNotPrepared)
	must(t, newSpace(t).Restore(t.Context(), "1", []workspace.Layer{store.layer("1", p)}, limits))
}

func TestRestoreRefusesWhatWasNotAnnounced(t *testing.T) {
	t.Parallel()
	s, store := newSpace(t), newStorage(t)
	s.write(t, "file", "content")
	layer := s.save(t, store, "1", "", nil)[0]
	last := len(layer.Chunks) - 1
	garbage := []byte("not an archive")
	sum := sha256.Sum256(garbage)
	must(t, workspace.Put(t.Context(), io.NewSectionReader(bytes.NewReader(garbage), 0, int64(len(garbage))),
		workspace.Target{URL: store.chunkURL("garbage", 0), Headers: http.Header{"X-Signed": {"yes"}}}))

	for what, tt := range map[string]struct {
		change func([]workspace.Source) []workspace.Source
		want   error
	}{
		"wrong hash": {func(c []workspace.Source) []workspace.Source { c[last].SHA256 = strings.Repeat("0", 64); return c }, workspace.ErrCorrupt},
		"too short":  {func(c []workspace.Source) []workspace.Source { c[last].Bytes++; return c }, workspace.ErrCorrupt},
		"too long":   {func(c []workspace.Source) []workspace.Source { c[0].Bytes--; return c }, workspace.ErrCorrupt},
		"incomplete": {func(c []workspace.Source) []workspace.Source { return c[:last] }, workspace.ErrCorrupt},
		"missing":    {func(c []workspace.Source) []workspace.Source { c[0].URL += "x"; return c }, workspace.ErrStorage},
		"garbage": {func([]workspace.Source) []workspace.Source {
			return []workspace.Source{{URL: store.chunkURL("garbage", 0), Chunk: workspace.Chunk{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(garbage))}}}
		}, workspace.ErrCorrupt},
	} {
		changed := workspace.Layer{Chunks: tt.change(slices.Clone(layer.Chunks))}
		wantErr(t, what, s.Restore(t.Context(), "1", []workspace.Layer{changed}, limits), tt.want)
	}
	must(t, s.Restore(t.Context(), "1", []workspace.Layer{layer}, limits))
	s.wantFiles(t, "file")
}

func TestLimitsAndArguments(t *testing.T) {
	t.Parallel()
	s, store := newSpace(t), newStorage(t)
	s.write(t, "one", "")
	s.write(t, "two", "")
	layers := s.save(t, store, "1", "", nil)
	for what, tt := range map[string]struct {
		id     string
		limits workspace.Limits
		want   error
	}{
		"files":     {"2", workspace.Limits{MaxBytes: limits.MaxBytes, MaxFiles: 1}, workspace.ErrTooLarge},
		"bytes":     {"2", workspace.Limits{MaxBytes: 1, MaxFiles: limits.MaxFiles}, workspace.ErrTooLarge},
		"no limits": {"2", workspace.Limits{}, workspace.ErrInvalidArgument},
		"no ID":     {"", limits, workspace.ErrInvalidArgument},
	} {
		_, err := s.Prepare(t.Context(), tt.id, "", tt.limits)
		wantErr(t, "prepare: "+what, err, tt.want)
		s.wantStaged(t, 0)
		wantErr(t, "restore: "+what, newSpace(t).Restore(t.Context(), tt.id, layers, tt.limits), tt.want)
	}
	wantErr(t, "no layers", s.Restore(t.Context(), "1", nil, limits), workspace.ErrInvalidArgument)
	s.wantFiles(t, "one", "two")
}

func TestNewRejectsBadConfig(t *testing.T) {
	t.Parallel()
	valid := newSpace(t).config
	link := filepath.Join(t.TempDir(), "link")
	must(t, os.Symlink(valid.Dir, link))
	for what, change := range map[string]func(*workspace.Config){
		"no Quiesce":           func(c *workspace.Config) { c.Quiesce = nil },
		"negative chunks":      func(c *workspace.Config) { c.ChunkBytes = -1 },
		"relative directory":   func(c *workspace.Config) { c.Dir = "workspace" },
		"missing directory":    func(c *workspace.Config) { c.StagingDir += "/missing" },
		"staging in workspace": func(c *workspace.Config) { c.StagingDir = link },
		"workspace in staging": func(c *workspace.Config) { c.StagingDir = filepath.Dir(c.Dir) },
	} {
		config := valid
		change(&config)
		if _, err := workspace.New(config); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
}
