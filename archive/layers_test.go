package archive_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"pgregory.net/rapid"

	"github.com/illumination-k/hakoniwa/archive"
)

// session is a workspace with its layers, as Hakoniwa would keep them.
type session struct {
	t      testTB
	dir    string
	index  *archive.Index
	layers [][]byte
}

func newSession(t testTB) *session { return &session{t: t, dir: t.TempDir()} }

// save adds a layer on top of at most keep others, and tells whether there was
// anything to save.
func (s *session) save(keep int) bool {
	s.t.Helper()
	layer, err := archive.CreateLayerKeeping(s.t.Context(), s.dir, s.t.TempDir(), s.index, archive.Options{Patterns: archive.SecretsPatterns()}, keep)
	must(s.t, err)
	s.index = layer.Index
	if layer.File == nil {
		if layer.Keep != len(s.layers) {
			s.t.Fatalf("unchanged, but Keep = %d of %d", layer.Keep, len(s.layers))
		}
		return false
	}
	s.layers = append(s.layers[:layer.Keep:layer.Keep], read(s.t, layer.File.Path))
	return true
}

func readers(layers ...[]byte) []io.Reader {
	all := make([]io.Reader, 0, len(layers))
	for _, layer := range layers {
		all = append(all, bytes.NewReader(layer))
	}
	return all
}

func restore(t testTB, layers ...[]byte) (string, *archive.Index) {
	t.Helper()
	dir := t.TempDir()
	makeDeletable(t, dir)
	index, err := archive.ExtractLayers(t.Context(), readers(layers...), dir, archive.Options{})
	must(t, err)
	return dir, index
}

func (s *session) wantRestorable() {
	s.t.Helper()
	want, _ := kept(s.t, s.dir)
	dir, _ := restore(s.t, s.layers...)
	if got, _ := kept(s.t, dir); !slices.Equal(got, want) {
		s.t.Fatalf("restored:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// entriesOf lists the names in a layer.
func entriesOf(t testTB, layer []byte) []string {
	t.Helper()
	decompressor, err := zstd.NewReader(bytes.NewReader(layer))
	must(t, err)
	defer decompressor.Close()
	var names []string
	for r := tar.NewReader(decompressor); ; {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		must(t, err)
		name := header.Name
		if name == "deleted" {
			content, err := io.ReadAll(r)
			must(t, err)
			name += " " + strings.ReplaceAll(string(content), "\x00", ";")
		}
		names = append(names, name)
	}
}

const all = 1000 // layers to keep

// Each case is one change, and what the layer for it must have.
func TestLayerHasOnlyChanges(t *testing.T) {
	for name, test := range map[string]struct {
		change func(t *testing.T, dir string)
		want   []string // nil for no layer
	}{
		"nothing": {func(*testing.T, string) {}, nil},
		"new file": {func(t *testing.T, dir string) {
			write(t, dir, "a/new", "x")
		}, []string{"workspace/a/", "workspace/a/new"}},
		// The times would hide that, if not for the change time.
		"same size and time": {func(t *testing.T, dir string) {
			name := filepath.Join(dir, "a/b/file")
			info, err := os.Stat(name)
			must(t, err)
			must(t, os.WriteFile(name, []byte("CONTENT"), 0o600))
			must(t, os.Chtimes(name, time.Time{}, info.ModTime()))
		}, []string{"workspace/a/", "workspace/a/b/", "workspace/a/b/file"}},
		"mode of a directory": {func(t *testing.T, dir string) {
			must(t, chmod(filepath.Join(dir, "a"), 0o700))
		}, []string{"workspace/a/"}},
		"temporary file": {func(t *testing.T, dir string) {
			write(t, dir, "a/temporary", "x")
			must(t, os.Remove(filepath.Join(dir, "a/temporary")))
		}, nil},
		"deleted tree": {func(t *testing.T, dir string) {
			must(t, os.RemoveAll(filepath.Join(dir, "a")))
		}, []string{"deleted a;"}},
		"moved tree": {func(t *testing.T, dir string) {
			must(t, os.Rename(filepath.Join(dir, "a/b"), filepath.Join(dir, "c")))
		}, []string{"deleted a/b;", "workspace/c/", "workspace/c/file"}},
		"file instead of a tree": {func(t *testing.T, dir string) {
			must(t, os.RemoveAll(filepath.Join(dir, "a")))
			write(t, dir, "a", "x")
		}, []string{"deleted a;", "workspace/a"}},
		"tree instead of a file": {func(t *testing.T, dir string) {
			must(t, os.Remove(filepath.Join(dir, "one")))
			write(t, dir, "one/file", "x")
			must(t, os.Remove(filepath.Join(dir, "two")))
		}, []string{"deleted two;", "workspace/one/", "workspace/one/file"}},
		"another hard link": {func(t *testing.T, dir string) {
			must(t, os.Link(filepath.Join(dir, "one"), filepath.Join(dir, "z")))
		}, []string{"workspace/one", "workspace/two", "workspace/z"}},
		// The other name looks as before.
		"moved hard link": {func(t *testing.T, dir string) {
			must(t, os.Rename(filepath.Join(dir, "x"), filepath.Join(dir, "y")))
		}, []string{"deleted x;", "workspace/linked", "workspace/y/", "workspace/y/link"}},
		"file that became a secret": {func(t *testing.T, dir string) {
			must(t, os.Rename(filepath.Join(dir, "a"), filepath.Join(dir, ".ssh")))
		}, []string{"deleted a;"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			write(t, s.dir, "a/b/file", "content")
			write(t, s.dir, "one", "linked")
			must(t, os.Link(filepath.Join(s.dir, "one"), filepath.Join(s.dir, "two")))
			write(t, s.dir, "linked", "x")
			must(t, os.Mkdir(filepath.Join(s.dir, "x"), 0o750))
			must(t, os.Link(filepath.Join(s.dir, "linked"), filepath.Join(s.dir, "x/link")))
			if !s.save(all) {
				t.Fatal("the first layer is missing")
			}
			test.change(t, s.dir)
			if saved := s.save(all); saved != (test.want != nil) {
				t.Errorf("saved = %t, want entries %q", saved, test.want)
			}
			if got := entriesOf(t, s.layers[len(s.layers)-1]); test.want != nil && !slices.Equal(got, test.want) {
				t.Errorf("entries = %q, want %q", got, test.want)
			}
			s.wantRestorable()
			if s.save(all) {
				t.Error("saved again without a change")
			}
		})
	}
}

// Moving a directory leaves no trace at hard links to the files in it. So if that
// takes the name away that has the content, only the names tell.
func TestLayerWhenLinkedContentDisappears(t *testing.T) {
	s := newSession(t)
	write(t, s.dir, "a/file", "content")
	must(t, os.Link(filepath.Join(s.dir, "a/file"), filepath.Join(s.dir, "link")))
	s.save(all)
	must(t, os.Rename(filepath.Join(s.dir, "a"), filepath.Join(s.dir, ".ssh")))
	s.save(all)
	s.wantRestorable()
}

// A merged layer must still hide what the layers in it deleted, even if there is
// something else of that name by now.
func TestMergedLayerKeepsDeletions(t *testing.T) {
	s := newSession(t)
	write(t, s.dir, "a/old", "x")
	s.save(all)
	must(t, os.RemoveAll(filepath.Join(s.dir, "a")))
	write(t, s.dir, "a", "a file")
	s.save(all)
	must(t, os.Remove(filepath.Join(s.dir, "a")))
	write(t, s.dir, "a/new", "x")
	s.save(1)
	if len(s.layers) != 2 {
		t.Fatalf("%d layers, want 2", len(s.layers))
	}
	s.wantRestorable()
}

func TestCreateLayerMergesSmallLayers(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "big", strings.Repeat("x", 10<<20))
	var index *archive.Index
	save := func(wantKeep int) {
		t.Helper()
		layer, err := archive.CreateLayer(t.Context(), dir, t.TempDir(), index, archive.Options{})
		must(t, err)
		if layer.File == nil || layer.Keep != wantKeep {
			t.Fatalf("layer = %+v, want one on top of %d", layer, wantKeep)
		}
		index = layer.Index
	}
	save(0)
	for i := range 3 {
		write(t, dir, fmt.Sprint(i), "x")
		save(1)
	}
	write(t, dir, "big2", strings.Repeat("x", 10<<20))
	save(0)
}

// packDeleted is a layer with only a list of paths, which pack would leave blank.
func packDeleted(t *testing.T, content string) []byte {
	t.Helper()
	var out bytes.Buffer
	compressor, err := zstd.NewWriter(&out)
	must(t, err)
	w := tar.NewWriter(compressor)
	must(t, w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "deleted", Size: int64(len(content))}))
	_, err = io.WriteString(w, content)
	must(t, err)
	must(t, w.Close())
	must(t, compressor.Close())
	return out.Bytes()
}

func TestExtractLayersRejectsInvalid(t *testing.T) {
	file := func(name string) tar.Header { return tar.Header{Typeflag: tar.TypeReg, Name: name} }
	base := pack(t, file("workspace/file"))
	link := tar.Header{Typeflag: tar.TypeLink, Name: "workspace/link", Linkname: "workspace/file"}
	for name, layers := range map[string][][]byte{
		"no layers":                     {},
		"list in the oldest layer":      {packDeleted(t, "a\x00")},
		"list without an end":           {base, packDeleted(t, "a")},
		"empty list":                    {base, packDeleted(t, "")},
		"empty path":                    {base, packDeleted(t, "a\x00\x00")},
		"list that is a directory":      {base, pack(t, tar.Header{Typeflag: tar.TypeDir, Name: "deleted"})},
		"huge list":                     {base, packDeleted(t, strings.Repeat("a", 64<<20)+"\x00")},
		"link to a link":                {base, pack(t, file("workspace/file"), link, tar.Header{Typeflag: tar.TypeLink, Name: "workspace/other", Linkname: "workspace/link"})},
		"path outside":                  {base, packDeleted(t, "../a\x00")},
		"list not at the beginning":     {base, pack(t, file("workspace/a"), file("deleted"))},
		"parent only in an older layer": {pack(t, tar.Header{Typeflag: tar.TypeDir, Name: "workspace/a"}), pack(t, file("workspace/a/b"))},
		"link to an older layer":        {base, pack(t, link)},
		"link to a replaced file":       {pack(t, file("workspace/file"), link), pack(t, file("workspace/file"))},
		"link to a deleted file":        {pack(t, file("workspace/file"), link), packDeleted(t, "file\x00")},
		"damaged older layer":           {base[:len(base)-5], pack(t, file("workspace/a"))},
	} {
		if _, err := archive.ExtractLayers(t.Context(), readers(layers...), t.TempDir(), archive.Options{}); !errors.Is(err, archive.ErrInvalid) {
			t.Errorf("%s: error = %v, want ErrInvalid", name, err)
		}
	}
}

// What is a directory in an old layer may be a symlink in a newer one.
func TestExtractLayersWritesNothingThroughSymlinks(t *testing.T) {
	outside := t.TempDir()
	old := pack(t, tar.Header{Typeflag: tar.TypeDir, Name: "workspace/a"}, tar.Header{Typeflag: tar.TypeReg, Name: "workspace/a/evil", Size: 1})
	for _, target := range []string{outside, "inside"} {
		dir, _ := restore(t, old, pack(t,
			tar.Header{Typeflag: tar.TypeDir, Name: "workspace/inside"},
			tar.Header{Typeflag: tar.TypeSymlink, Name: "workspace/a", Linkname: target}))
		if got := append(tree(t, outside), tree(t, filepath.Join(dir, "inside"))...); len(got) != 0 {
			t.Errorf("wrote %q", got)
		}
	}
}

// The limits are for what is restored, not for what the layers add up to.
func TestExtractLayersLimits(t *testing.T) {
	s := newSession(t)
	write(t, s.dir, "a", strings.Repeat("a", 30_000))
	s.save(all)
	write(t, s.dir, "a", strings.Repeat("b", 30_000))
	s.save(all)
	write(t, s.dir, "b", strings.Repeat("b", 30_000))
	s.save(all)
	extract := func(opts archive.Options) error {
		_, err := archive.ExtractLayers(t.Context(), readers(s.layers...), t.TempDir(), opts)
		return err
	}
	must(t, extract(archive.Options{MaxBytes: 60_000, MaxFiles: 2, MaxSingleFile: 30_000}))
	wantLimit(t, extract(archive.Options{MaxBytes: 59_999}), archive.LimitError{Kind: archive.LimitBytes, Limit: 59_999, Actual: 60_000, Entry: "workspace/a"})
	wantLimit(t, extract(archive.Options{MaxFiles: 1}), archive.LimitError{Kind: archive.LimitFiles, Limit: 1, Actual: 2, Entry: "workspace/a"})
}

// An unchanged part counts for the limits of Create too.
func TestCreateLayerLimits(t *testing.T) {
	s := newSession(t)
	write(t, s.dir, "a", strings.Repeat("a", 30_000))
	s.save(all)
	write(t, s.dir, "b", "x")
	_, err := archive.CreateLayer(t.Context(), s.dir, t.TempDir(), s.index, archive.Options{MaxBytes: 30_000})
	wantLimit(t, err, archive.LimitError{Kind: archive.LimitBytes, Limit: 30_000, Actual: 30_001, Entry: "workspace/b"})
}

// Frames are independent, so a cut between them leaves intact zstd.
func TestExtractRejectsMissingFrames(t *testing.T) {
	var out bytes.Buffer
	compressor, err := zstd.NewWriter(&out)
	must(t, err)
	w := tar.NewWriter(compressor)
	must(t, w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "workspace/file", Size: 2048}))
	_, err = w.Write(make([]byte, 2048))
	must(t, err)
	must(t, w.Flush())
	must(t, compressor.Close())
	err = archive.Extract(t.Context(), bytes.NewReader(out.Bytes()), t.TempDir(), archive.Options{})
	wantOnly(t, err, archive.ErrInvalid)
}

// Several frames, and files on both sides of what is buffered.
func TestRoundTripOfLargeFiles(t *testing.T) {
	dir := t.TempDir()
	for i, size := range []int{1<<20 - 1, 1 << 20, 1<<20 + 1, 20 << 20} {
		content := make([]byte, size)
		for j := range content {
			content[j] = byte(j * (i + 3) >> 7 & 0xff)
		}
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), content, 0o600))
	}
	file, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{})
	must(t, err)
	restored, _ := restore(t, read(t, file.Path))
	if !slices.Equal(tree(t, restored), tree(t, dir)) {
		t.Error("the restored files differ")
	}
}

// change does something to a random part of the workspace.
func change(t *rapid.T, dir string) {
	tb := wrap(t)
	paths, dirs := []string{}, []string{dir}
	must(tb, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		paths = append(paths, path)
		if entry.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	}))
	// Few names, so that they are used again for something else.
	fresh := func(label string) string {
		name := rapid.SampledFrom([]string{"a", "b", "c", "d", ".ssh"}).Draw(t, label)
		return filepath.Join(rapid.SampledFrom(dirs).Draw(t, label+" parent"), name)
	}
	some := func(label string) string {
		if len(paths) == 0 {
			return dir + "/missing"
		}
		return rapid.SampledFrom(paths).Draw(t, label)
	}
	// Changes that are impossible here simply fail.
	switch rapid.SampledFrom([]string{"file", "file", "dir", "symlink", "link", "link", "remove", "move", "move", "replace", "mode"}).Draw(t, "change") {
	case "file":
		_ = os.WriteFile(fresh("file"), contents.Draw(t, "content"), 0o600)
	case "dir":
		_ = os.Mkdir(fresh("dir"), 0o700)
	case "symlink":
		_ = os.Symlink("a", fresh("symlink"))
	case "link":
		// Symlinks with several names are not kept as such.
		linked := some("linked")
		if info, err := os.Lstat(linked); err == nil && info.Mode().IsRegular() {
			_ = os.Link(linked, fresh("link"))
		}
	case "remove":
		_ = os.RemoveAll(some("removed"))
	case "move":
		_ = os.Rename(some("moved"), fresh("target"))
	case "replace":
		path := some("replaced")
		_ = os.RemoveAll(path)
		_ = os.WriteFile(path, []byte("x"), 0o600)
	case "mode":
		_ = chmod(some("mode of"), 0o700|fs.FileMode(rapid.Uint32Range(0, 0o77).Draw(t, "mode")))
	}
}

// Whatever happens to a workspace, every generation must be restorable, also
// after going on from a restored one.
func TestPropertyLayers(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		tb := wrap(t)
		type generation struct {
			layers [][]byte
			want   []string
		}
		count := rapid.IntRange(1, 8).Draw(t, "generations")
		generations := make([]generation, 0, count)
		s := newSession(tb)
		for range count {
			if len(generations) > 0 && rapid.IntRange(0, 3).Draw(t, "restore") == 0 {
				from := rapid.SampledFrom(generations).Draw(t, "from")
				s.layers = from.layers
				s.dir, s.index = restore(tb, s.layers...)
				if s.save(all) {
					t.Fatal("a restored workspace counts as changed")
				}
			}
			for range rapid.IntRange(0, 6).Draw(t, "changes") {
				change(t, s.dir)
			}
			s.save(rapid.IntRange(0, 8).Draw(t, "keep"))
			want, _ := kept(tb, s.dir)
			generations = append(generations, generation{s.layers, want})
		}
		for i, g := range generations {
			dir, _ := restore(tb, g.layers...)
			if got, _ := kept(tb, dir); !slices.Equal(got, g.want) {
				t.Fatalf("generation %d restored:\n%s\nwant:\n%s", i, strings.Join(got, "\n"), strings.Join(g.want, "\n"))
			}
		}
	})
}

// Programs can write again as soon as these return. What they write must get
// another time than what the index has.
func TestLayersWaitForTheClock(t *testing.T) {
	const tick = 20 * time.Millisecond
	dir := t.TempDir()
	start := time.Now()
	layer, err := archive.CreateLayer(t.Context(), dir, t.TempDir(), nil, archive.Options{})
	must(t, err)
	if took := time.Since(start); took < tick {
		t.Errorf("CreateLayer took only %v", took)
	}
	content := read(t, layer.File.Path)
	start = time.Now()
	_, err = archive.ExtractLayers(t.Context(), readers(content), t.TempDir(), archive.Options{})
	must(t, err)
	if took := time.Since(start); took < tick {
		t.Errorf("ExtractLayers took only %v", took)
	}
}

// Small files are written in the background, so a failure comes late.
func TestExtractReportsFailureToWrite(t *testing.T) {
	const more = 100
	headers := make([]tar.Header, 0, 1+more)
	headers = append(headers, tar.Header{Typeflag: tar.TypeReg, Name: "workspace/" + strings.Repeat("x", 300)})
	for i := range more {
		headers = append(headers, tar.Header{Typeflag: tar.TypeReg, Name: fmt.Sprintf("workspace/%d", i)})
	}
	for _, some := range [][]tar.Header{headers, headers[:1]} {
		err := archive.Extract(t.Context(), bytes.NewReader(pack(t, some...)), t.TempDir(), archive.Options{})
		if !errors.Is(err, syscall.ENAMETOOLONG) {
			t.Errorf("error = %v, want %v", err, syscall.ENAMETOOLONG)
		}
	}
}
