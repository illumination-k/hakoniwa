package archive_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/illumination-k/hakoniwa/archive"
)

const limit = 10 << 20

func must(t testTB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t testTB, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	must(t, os.MkdirAll(filepath.Dir(path), 0o750))
	must(t, os.WriteFile(path, []byte(content), 0o600))
}

// chmod takes modes as an untrusted workspace has them.
func chmod(path string, mode fs.FileMode) error {
	return os.Chmod(path, mode) //nolint:gosec // any mode is fine in a test directory
}

func read(t testTB, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path) //nolint:gosec // test files
	must(t, err)
	return content
}

// create leaves out secrets, as Hakoniwa does.
func create(t testTB, dir string) *archive.File {
	t.Helper()
	file, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{MaxBytes: limit, Patterns: archive.SecretsPatterns()})
	must(t, err)
	return file
}

func extract(t testTB, file *archive.File) string {
	t.Helper()
	r, err := os.Open(file.Path)
	must(t, err)
	defer func() { _ = r.Close() }()
	dir := t.TempDir()
	must(t, archive.Extract(t.Context(), r, dir, archive.Options{MaxBytes: limit}))
	return dir
}

// tree describes everything below dir that an archive keeps.
func tree(t testTB, dir string) []string {
	t.Helper()
	var entries []string
	must(t, filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		line := fmt.Sprintf("%q %v", strings.TrimPrefix(path, dir+"/"), info.Mode())
		switch info.Mode().Type() {
		case 0:
			line += fmt.Sprintf(" %x %d", sha256.Sum256(read(t, path)), info.ModTime().UnixNano())
		case fs.ModeSymlink:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			line += " -> " + target
		}
		entries = append(entries, line)
		return nil
	}))
	return entries
}

func richTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "a/b/file", "content")
	write(t, dir, "a-b", "sorts between a and a/b as a string")
	write(t, dir, "empty", "")
	write(t, dir, "big", strings.Repeat("0123456789", 100_000))
	write(t, dir, "箱庭/"+strings.Repeat("long", 50), "unicode and long")
	write(t, dir, "not-utf8-\xff", "x")
	write(t, dir, "script", "#!/bin/sh\n")
	must(t, chmod(filepath.Join(dir, "script"), 0o755))
	must(t, os.Chtimes(filepath.Join(dir, "script"), time.Time{}, time.Date(2001, 2, 3, 4, 5, 6, 789, time.UTC)))
	must(t, os.Mkdir(filepath.Join(dir, "empty-dir"), 0o750))
	must(t, os.Symlink("../a/b/file", filepath.Join(dir, "empty-dir", "inside")))
	must(t, os.Symlink("/usr/bin/python3", filepath.Join(dir, "absolute")))
	must(t, os.Symlink("nowhere", filepath.Join(dir, "dangling")))
	must(t, os.Link(filepath.Join(dir, "a/b/file"), filepath.Join(dir, "hard")))
	// Module caches are full of read-only directories.
	write(t, dir, "readonly/file", "x")
	must(t, chmod(filepath.Join(dir, "readonly/file"), 0o444))
	must(t, chmod(filepath.Join(dir, "readonly"), 0o555))
	t.Cleanup(func() { _ = chmod(filepath.Join(dir, "readonly"), 0o755) })
	return dir
}

func TestRoundTrip(t *testing.T) {
	dir := richTree(t)
	file := create(t, dir)
	restored := extract(t, file)
	t.Cleanup(func() { _ = chmod(filepath.Join(restored, "readonly"), 0o755) })
	if got, want := tree(t, restored), tree(t, dir); !slices.Equal(got, want) {
		t.Errorf("restored:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if file.Empty {
		t.Error("Empty is set")
	}
	if file.FileCount != 12 {
		t.Errorf("FileCount = %d, want 12", file.FileCount)
	}
	first, err := os.Stat(filepath.Join(restored, "a/b/file"))
	must(t, err)
	second, err := os.Stat(filepath.Join(restored, "hard"))
	must(t, err)
	if !os.SameFile(first, second) {
		t.Error("the hard link became a copy")
	}
	// This is what lets an untouched, restored session report "unchanged".
	if again := create(t, restored); again.SHA256 != file.SHA256 {
		t.Error("archiving the restored tree gives a different archive")
	}
}

func TestDeterministic(t *testing.T) {
	dir := richTree(t)
	first := create(t, dir)
	// Reading and adding then removing files must not count as a change.
	write(t, dir, "a/temporary", "x")
	must(t, os.Remove(filepath.Join(dir, "a/temporary")))
	must(t, os.Chtimes(filepath.Join(dir, "a-b"), time.Now().Add(time.Hour), time.Time{}))
	second := create(t, dir)
	if first.SHA256 != second.SHA256 || first.Size != second.Size {
		t.Errorf("archives differ: %x (%d bytes) and %x (%d bytes)", first.SHA256, first.Size, second.SHA256, second.Size)
	}
	content := read(t, first.Path)
	if sha256.Sum256(content) != first.SHA256 || int64(len(content)) != first.Size {
		t.Error("the reported SHA-256 and size do not describe the file")
	}
	write(t, dir, "a-b", "changed")
	if third := create(t, dir); third.SHA256 == first.SHA256 {
		t.Error("a changed tree gives the same archive")
	}
}

func TestEmptyWorkspace(t *testing.T) {
	file := create(t, t.TempDir())
	if file.Size == 0 || file.FileCount != 0 || !file.Empty {
		t.Errorf("file = %+v, want a non-empty archive without files", file)
	}
	if got := tree(t, extract(t, file)); len(got) != 0 {
		t.Errorf("restored %q, want nothing", got)
	}
}

func TestExcludesSecretsAndSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	for _, secret := range []string{
		".env", ".env.local", ".env.example.local", "sub/.env", "sub/tls.key", "a.p12", "a.pfx",
		"id_rsa", "id_rsa.pub", "sub/id_ed25519", "id_ecdsa_sk", "id_dsa", ".npmrc", "sub/.pypirc",
		".envrc", "sub/.envrc", ".netrc", "sub/.git-credentials", "sub/.kube/config", ".docker/config.json",
		".ssh/known_hosts", "sub/.ssh/keys/deploy", ".gnupg/pubring.kbx", ".aws/credentials", ".aws/config",
		".aws/sso/cache/token.json", ".aws/.env.example", "sub/.azure/msal_token_cache.json",
	} {
		write(t, dir, secret, "secret")
	}
	kept := []string{
		".docker/daemon.json", ".env.dist", ".env.example", ".env.sample", ".env.template",
		"aws/config", "config", "credentials", "env", "ssh/config", "sub/cacert.pem", "sub/keyboard",
	}
	for _, name := range kept {
		write(t, dir, name, "kept")
	}
	must(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600))
	must(t, syscall.Mknod(filepath.Join(dir, "socket"), syscall.S_IFSOCK|0o600, 0))

	restored := extract(t, create(t, dir))
	var got []string
	must(t, fs.WalkDir(os.DirFS(restored), ".", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			got = append(got, path)
		}
		return err
	}))
	if !slices.Equal(got, kept) {
		t.Errorf("restored %q, want %q", got, kept)
	}
}

func TestCreateFailureLeavesNoFile(t *testing.T) {
	dir, temp := t.TempDir(), t.TempDir()
	write(t, dir, "big", strings.Repeat("x", 100_000))
	if _, err := archive.Create(t.Context(), dir, temp, archive.Options{MaxBytes: 50_000}); !errors.Is(err, archive.ErrTooLarge) {
		t.Errorf("error = %v, want ErrTooLarge", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := archive.Create(canceled, dir, temp, archive.Options{MaxBytes: limit}); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if got := tree(t, temp); len(got) != 0 {
		t.Errorf("left behind %q", got)
	}
}

// The smallest limit that Create accepts must also do for Extract.
func TestLimitIsSymmetric(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a/file", strings.Repeat("x", 3000))
	size := int64(512)
	for ; ; size += 512 {
		file, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{MaxBytes: size})
		if errors.Is(err, archive.ErrTooLarge) {
			continue
		}
		must(t, err)
		content := read(t, file.Path)
		must(t, archive.Extract(t.Context(), bytes.NewReader(content), t.TempDir(), archive.Options{MaxBytes: size}))
		if err := archive.Extract(t.Context(), bytes.NewReader(content), t.TempDir(), archive.Options{MaxBytes: size - 1}); !errors.Is(err, archive.ErrTooLarge) {
			t.Errorf("error below the limit = %v, want ErrTooLarge", err)
		}
		return
	}
}

// pack builds an archive that Create would not.
func pack(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var out bytes.Buffer
	compressor, err := zstd.NewWriter(&out)
	must(t, err)
	w := tar.NewWriter(compressor)
	for _, header := range headers {
		header.Mode = 0o755
		must(t, w.WriteHeader(&header))
		_, err := w.Write(make([]byte, header.Size))
		must(t, err)
	}
	must(t, w.Close())
	must(t, compressor.Close())
	return out.Bytes()
}

func TestExtractRejectsMaliciousArchives(t *testing.T) {
	outside := t.TempDir()
	write(t, outside, "victim", "untouched")
	file := func(name string) tar.Header { return tar.Header{Typeflag: tar.TypeReg, Name: name, Size: 1} }
	dir := func(name string) tar.Header { return tar.Header{Typeflag: tar.TypeDir, Name: name} }
	symlink := func(name, target string) tar.Header {
		return tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}
	}
	hardlink := func(name, target string) tar.Header {
		return tar.Header{Typeflag: tar.TypeLink, Name: name, Linkname: target}
	}
	tests := map[string][]tar.Header{
		"parent path":                  {file("workspace/../evil")},
		"bare parent":                  {file("../evil")},
		"hidden parent path":           {dir("workspace/a"), file("workspace/a/../../evil")},
		"absolute path":                {file(outside + "/evil")},
		"absolute below root":          {file("workspace/" + outside + "/evil")},
		"outside the root":             {file("other/evil")},
		"the root itself":              {dir("workspace/")},
		"dot":                          {dir("workspace/.")},
		"through absolute symlink":     {symlink("workspace/link", outside), file("workspace/link/evil")},
		"through relative symlink":     {symlink("workspace/link", ".."), file("workspace/link/evil")},
		"through symlink inside":       {dir("workspace/a"), symlink("workspace/link", "a"), file("workspace/link/evil")},
		"directory through symlink":    {symlink("workspace/link", outside), dir("workspace/link/evil")},
		"overwrite through symlink":    {symlink("workspace/link", outside+"/victim"), file("workspace/link")},
		"directory over symlink":       {symlink("workspace/link", outside), dir("workspace/link"), file("workspace/link/evil")},
		"symlink over directory":       {dir("workspace/a"), symlink("workspace/a", outside), file("workspace/a/evil")},
		"hard link to absolute path":   {hardlink("workspace/evil", outside+"/victim")},
		"hard link to parent":          {hardlink("workspace/evil", "workspace/../victim")},
		"hard link through symlink":    {symlink("workspace/link", outside), hardlink("workspace/evil", "workspace/link/victim")},
		"hard link to symlink":         {symlink("workspace/link", outside+"/victim"), hardlink("workspace/evil", "workspace/link")},
		"hard link to missing file":    {hardlink("workspace/evil", "workspace/missing")},
		"duplicate file":               {file("workspace/a"), file("workspace/a")},
		"missing parent directory":     {file("workspace/a/b")},
		"fifo":                         {{Typeflag: tar.TypeFifo, Name: "workspace/fifo"}},
		"device":                       {{Typeflag: tar.TypeChar, Name: "workspace/null", Devmajor: 1, Devminor: 3}},
		"symlink with an empty target": {{Typeflag: tar.TypeSymlink, Name: "workspace/link"}},
	}
	for name, headers := range tests {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			workspace := filepath.Join(parent, "workspace")
			must(t, os.Mkdir(workspace, 0o750))
			err := archive.Extract(t.Context(), bytes.NewReader(pack(t, headers...)), workspace, archive.Options{MaxBytes: limit})
			if !errors.Is(err, archive.ErrInvalid) {
				t.Errorf("error = %v, want ErrInvalid", err)
			}
			entries, err := os.ReadDir(parent)
			must(t, err)
			if len(entries) != 1 {
				t.Errorf("wrote next to the workspace: %v", entries)
			}
			if got := tree(t, outside); len(got) != 1 {
				t.Errorf("wrote outside the workspace: %q", got)
			}
			if content := read(t, filepath.Join(outside, "victim")); string(content) != "untouched" {
				t.Errorf("victim = %q", content)
			}
		})
	}
}

func TestExtractRejectsBombs(t *testing.T) {
	many := make([]tar.Header, 0, 1000)
	for i := range 1000 {
		many = append(many, tar.Header{Typeflag: tar.TypeReg, Name: fmt.Sprintf("workspace/%d", i)})
	}
	for name, content := range map[string][]byte{
		"one big file":     pack(t, tar.Header{Typeflag: tar.TypeReg, Name: "workspace/a", Size: 200_000}),
		"many empty files": pack(t, many...),
		"sparse file":      sparseBomb(t),
	} {
		if err := archive.Extract(t.Context(), bytes.NewReader(content), t.TempDir(), archive.Options{MaxBytes: 100_000}); !errors.Is(err, archive.ErrTooLarge) {
			t.Errorf("%s: error = %v, want ErrTooLarge", name, err)
		}
	}
}

// sparseBomb is a file of 1 TiB that occupies nothing in the archive. It looks
// like a regular file to readers, and the tar writer refuses to produce one, so
// assemble it by hand.
func sparseBomb(t *testing.T) []byte {
	t.Helper()
	var records string
	for _, record := range []string{"GNU.sparse.map=0,0", "GNU.sparse.numblocks=1", "GNU.sparse.size=1099511627776"} {
		records += fmt.Sprintf("%d %s\n", len(record)+4, record) // all lengths have two digits
	}
	content := rawHeader("pax", tar.TypeXHeader, len(records))
	content = append(content, records...)
	content = append(content, make([]byte, 512-len(records))...)
	content = append(content, rawHeader("workspace/sparse", tar.TypeReg, 0)...)
	content = append(content, make([]byte, 1024)...)

	var out bytes.Buffer
	compressor, err := zstd.NewWriter(&out)
	must(t, err)
	_, err = compressor.Write(content)
	must(t, err)
	must(t, compressor.Close())
	return out.Bytes()
}

func rawHeader(name string, typeflag byte, size int) []byte {
	block := make([]byte, 512)
	copy(block, name)
	copy(block[100:], "0000644\x000000000\x000000000\x00")
	copy(block[124:], fmt.Sprintf("%011o\x0000000000000\x00        ", size))
	block[156] = typeflag
	copy(block[257:], "ustar\x0000")
	var sum int
	for _, b := range block {
		sum += int(b)
	}
	copy(block[148:], fmt.Sprintf("%06o\x00 ", sum))
	return block
}

func TestExtractRejectsDamage(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "file", strings.Repeat("content", 1000))
	content := read(t, create(t, dir).Path)
	flipped := bytes.Clone(content)
	flipped[len(flipped)/2] ^= 0xff
	for name, damaged := range map[string][]byte{
		"empty":     nil,
		"garbage":   []byte("not an archive"),
		"truncated": content[:len(content)-10],
		"bit flip":  flipped,
	} {
		err := archive.Extract(t.Context(), bytes.NewReader(damaged), t.TempDir(), archive.Options{MaxBytes: limit})
		if !errors.Is(err, archive.ErrInvalid) {
			t.Errorf("%s: error = %v, want ErrInvalid", name, err)
		}
	}
}
