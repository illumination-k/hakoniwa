package archive_test

import (
	"bytes"
	"crypto/sha256"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"pgregory.net/rapid"

	"github.com/illumination-k/hakoniwa/internal/proptest"
)

// secrets are examples of names that are excluded, with everything below them.
var secrets = []string{".env", ".ssh"}

// names has bytes that are awkward in archives, including invalid UTF-8. They
// cannot spell an excluded name, so those are added, as is an exception.
var names = rapid.Custom(func(t *rapid.T) string {
	if rapid.IntRange(0, 3).Draw(t, "special") == 0 {
		return rapid.SampledFrom(append([]string{".env.example"}, secrets...)).Draw(t, "name")
	}
	alphabet := rapid.SampledFrom([]byte("ab.-= \n\\\xe7\xff"))
	return string(rapid.SliceOfN(alphabet, 1, 120).Draw(t, "bytes"))
}).Filter(func(name string) bool { return name != "." && name != ".." })

var contents = rapid.Custom(func(t *rapid.T) []byte {
	chunk := rapid.SliceOfN(rapid.Byte(), 0, 32).Draw(t, "chunk")
	return bytes.Repeat(chunk, rapid.IntRange(1, 5000).Draw(t, "repeat"))
})

// randomTree fills a new directory with files, directories and links. The
// owner can read everything, which archiving requires.
func randomTree(t *rapid.T) string {
	tb := proptest.Wrap(t)
	root := tb.TempDir()
	dirs := []string{root}
	var files []string
	modes := map[string]fs.FileMode{}
	for range rapid.IntRange(0, 15).Draw(t, "entries") {
		parent := rapid.SampledFrom(dirs).Draw(t, "parent")
		path := filepath.Join(parent, names.Draw(t, "name"))
		if _, err := os.Lstat(path); err == nil {
			continue
		}
		switch rapid.SampledFrom([]string{"file", "dir", "symlink", "hard link"}).Draw(t, "type") {
		case "file":
			must(tb, os.WriteFile(path, contents.Draw(t, "content"), 0o600))
			must(tb, chmod(path, 0o400|fs.FileMode(rapid.Uint32Range(0, 0o777).Draw(t, "mode"))))
			modified := time.Unix(rapid.Int64Range(0, 1<<31-1).Draw(t, "seconds"), rapid.Int64Range(0, 999_999_999).Draw(t, "nanoseconds"))
			must(tb, os.Chtimes(path, time.Time{}, modified))
			files = append(files, path)
		case "dir":
			must(tb, os.Mkdir(path, 0o700))
			dirs = append(dirs, path)
			modes[path] = 0o500 | fs.FileMode(rapid.Uint32Range(0, 0o777).Draw(t, "mode"))
		case "symlink":
			base := rapid.SampledFrom([]string{"", "../", "../../../", "/", "/nowhere/"}).Draw(t, "base")
			must(tb, os.Symlink(base+names.Draw(t, "target"), path))
		case "hard link":
			if len(files) > 0 {
				must(tb, os.Link(rapid.SampledFrom(files).Draw(t, "linked"), path))
			}
		}
	}
	makeDeletable(tb, root)
	// Only now, as nothing can be added to a read-only directory.
	for _, dir := range slices.Backward(dirs[1:]) {
		must(tb, chmod(dir, modes[dir]))
	}
	return root
}

// makeDeletable has an effect at the end: a directory can only be emptied by
// its owner if it is writable.
func makeDeletable(t proptest.TB, root string) {
	t.Cleanup(func() {
		must(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				return err
			}
			return chmod(path, 0o700)
		}))
	})
}

// kept is tree without what is excluded. Files with several names also tell the
// first one. So this is what the restored tree must look like.
func kept(t proptest.TB, dir string) (entries []string, files int64) {
	t.Helper()
	first := map[uint64]string{}
	for _, line := range tree(t, dir) {
		quoted, err := strconv.QuotedPrefix(line)
		must(t, err)
		name, err := strconv.Unquote(quoted)
		must(t, err)
		if slices.ContainsFunc(strings.Split(name, "/"), func(s string) bool { return slices.Contains(secrets, s) }) {
			continue
		}
		var stat unix.Stat_t
		must(t, unix.Lstat(filepath.Join(dir, name), &stat))
		if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
			files++
			if other, ok := first[stat.Ino]; ok {
				line += " same as " + other
			} else {
				first[stat.Ino] = quoted
			}
		}
		entries = append(entries, line)
	}
	return entries, files
}

func TestPropertyRoundTrip(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		tb := proptest.Wrap(t)
		dir := randomTree(t)
		file := create(tb, dir)
		restored := extract(tb, file)
		makeDeletable(tb, restored)
		want, files := kept(tb, dir)
		if got, _ := kept(tb, restored); !slices.Equal(got, want) {
			t.Fatalf("restored:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		// kept would also hide a secret that was restored.
		if got := tree(tb, restored); len(got) != len(want) {
			t.Fatalf("restored %q, want only %q", got, want)
		}
		content := read(tb, file.Path)
		if file.Empty != (len(want) == 0) || file.FileCount != files || file.Size != int64(len(content)) || file.SHA256 != sha256.Sum256(content) {
			t.Fatalf("file = %+v, want %d entries, %d of them files, and %d bytes with SHA-256 %x", file, len(want), files, len(content), sha256.Sum256(content))
		}
	})
}

// stir changes all times that are not archived: those of directories and
// symlinks, and the access times of files. The modification times of files are
// part of the archive.
func stir(t *rapid.T, dir string) {
	tb := proptest.Wrap(t)
	draw := func(what string) unix.Timespec {
		return unix.Timespec{Sec: rapid.Int64Range(0, 1<<31-1).Draw(t, what)}
	}
	must(tb, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		times := []unix.Timespec{draw("accessed"), {Nsec: unix.UTIME_OMIT}}
		if !entry.Type().IsRegular() {
			times[1] = draw("modified")
		}
		return unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW)
	}))
}

// A session that was just restored must count as unchanged: its workspace has
// other inodes and times than the archived one, but must give the same bytes.
func TestPropertyDeterministic(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		tb := proptest.Wrap(t)
		first := create(tb, randomTree(t))
		restored := extract(tb, first)
		makeDeletable(tb, restored)
		stir(t, restored)
		if second := create(tb, restored); !bytes.Equal(read(tb, first.Path), read(tb, second.Path)) {
			t.Fatal("archiving the restored tree gives different bytes")
		}
	})
}
