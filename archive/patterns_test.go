package archive_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/illumination-k/hakoniwa/archive"
)

// paths lists everything below dir.
func paths(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	must(t, filepath.WalkDir(dir, func(name string, _ fs.DirEntry, err error) error {
		if err == nil && name != dir {
			found = append(found, strings.TrimPrefix(name, dir+"/"))
		}
		return err
	}))
	return found
}

func TestPatterns(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{".env", "a.log", "keep.log", "logs/keep.log", "logs/sub/keep.log", "x/y/a.log", "x/y/keep.log", "!odd"} {
		write(t, dir, name, name)
	}
	must(t, os.Symlink("nowhere", filepath.Join(dir, "symlink.log")))
	must(t, os.Link(filepath.Join(dir, "a.log"), filepath.Join(dir, "zhard")))
	all := paths(t, dir)

	for name, test := range map[string]struct {
		patterns []string
		without  []string
	}{
		"none":                        {nil, nil},
		"no match":                    {[]string{"other"}, nil},
		"only exceptions":             {[]string{"!keep.log"}, nil},
		"any depth":                   {[]string{"a.log"}, []string{"a.log", "x/y/a.log"}},
		"symlink":                     {[]string{"symlink.*"}, []string{"symlink.log"}},
		"later hard link":             {[]string{"zhard"}, []string{"zhard"}},
		"exception":                   {[]string{"*.log", "!keep.log"}, []string{"a.log", "symlink.log", "x/y/a.log"}},
		"exception comes too early":   {[]string{"!a.log", "a.log"}, []string{"a.log", "x/y/a.log"}},
		"last of three wins":          {[]string{"a.log", "!a.log", "a.*"}, []string{"a.log", "x/y/a.log"}},
		"directory":                   {[]string{"logs"}, []string{"logs", "logs/keep.log", "logs/sub", "logs/sub/keep.log"}},
		"no exception in directory":   {[]string{"logs", "!keep.log", "!sub", "!logs/keep.log"}, []string{"logs", "logs/keep.log", "logs/sub", "logs/sub/keep.log"}},
		"exception for directory":     {[]string{"logs", "!logs"}, nil},
		"with parent":                 {[]string{"y/a.log"}, []string{"x/y/a.log"}},
		"with two parents":            {[]string{"x/*/a.log"}, []string{"x/y/a.log"}},
		"more elements than the path": {[]string{"w/x/y/a.log"}, nil},
		"escaped exclamation mark":    {[]string{`\!odd`}, []string{"!odd"}},
		"exception with escape":       {[]string{"*odd", `!\!odd`}, nil},
		"unescaped exclamation mark":  {[]string{"!odd"}, nil},
		"directory by path":           {[]string{"logs/sub", "!keep.log", "!sub/keep.log", "!logs/sub/keep.log"}, []string{"logs/sub", "logs/sub/keep.log"}},
		"slash in class":              {[]string{"[a/].log"}, []string{"a.log", "x/y/a.log"}},
		"slash in class and parent":   {[]string{"[y/]/[a/].log"}, []string{"x/y/a.log"}},
		"slash in class is no parent": {[]string{"y[/]a.log", "y[^b]a.log"}, nil},
		"bracket in class":            {[]string{`[\]/a].log`}, []string{"a.log", "x/y/a.log"}},
		"escaped bracket":             {[]string{`\[/a.log`}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			file, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{Patterns: test.patterns})
			must(t, err)
			want := slices.DeleteFunc(slices.Clone(all), func(name string) bool { return slices.Contains(test.without, name) })
			if got := paths(t, extract(t, file)); !slices.Equal(got, want) {
				t.Errorf("archived %q, want %q", got, want)
			}
		})
	}
}

func TestExtractIgnoresPatterns(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "file", "x")
	r, err := os.Open(create(t, dir).Path)
	must(t, err)
	defer func() { _ = r.Close() }()
	restored := t.TempDir()
	must(t, archive.Extract(t.Context(), r, restored, archive.Options{Patterns: []string{"file"}}))
	if got := paths(t, restored); !slices.Equal(got, []string{"file"}) {
		t.Errorf("restored %q, want the file", got)
	}
}

func TestCreateRejectsBadPatterns(t *testing.T) {
	temp := t.TempDir()
	for _, pattern := range []string{
		"", "!", "[", "![", "a[", ".ssh/", "/.ssh", "a//b",
		".", "..", "./.env", "!./.env", "../.env", "a/./b", "a/../b", "a/.", "a/..",
		`\`, `a\`, `!a\`, `*\`, `a/b\`, `[a\`, `.kube\/config`,
	} {
		if _, err := archive.Create(t.Context(), t.TempDir(), temp, archive.Options{Patterns: []string{"ok", pattern}}); !errors.Is(err, path.ErrBadPattern) {
			t.Errorf("%q: error = %v, want ErrBadPattern", pattern, err)
		}
	}
	if got := tree(t, temp); len(got) != 0 {
		t.Errorf("left behind %q", got)
	}
}

// writeSecretsTree has an example for every rule of SecretsPatterns, without
// symlinks.
func writeSecretsTree(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{
		".aws/.env.example", ".azure/msal_token_cache.json", ".docker/config.json", ".docker/daemon.json", ".env",
		".env.dist", ".env.example", ".env.example.local", ".env.local", ".env.sample/.env", ".env.sample/file",
		".envrc", ".git-credentials", ".gnupg/pubring.kbx", ".kube/cache/config", ".kube/config", ".netrc", ".npmrc",
		".pypirc", ".ssh/.env.example", ".ssh/id_rsa", ".ssh/keys/deploy", "cacert.pem", "cert.p12", "cert.pfx",
		"config", "id_dsa", "id_ecdsa_sk", "id_ed25519.pub", "id_rsa.pub", "src/.env", "src/.env.template",
		"src/.ssh/config", "src/main.go", "src/tls.key", "sub/.docker/config.json", "sub/.kube/config",
		"venv/.env/bin/python",
	} {
		write(t, dir, name, "content of "+name)
	}
	// The first name of this file is excluded, so the second one has the content.
	must(t, os.Link(filepath.Join(dir, ".env"), filepath.Join(dir, "hard")))
}

// The exclusion of secrets used to be built in. SecretsPatterns must give the
// very same archive, or else every session would count as changed. The hash is
// what the rules as they were built in give; it is the one of the tar stream,
// because other versions of the zstd library may compress differently. Symlinks
// are left to TestSecretsPatterns, as their mode depends on the system.
func TestSecretsPatternsGiveTheSameArchiveAsBefore(t *testing.T) {
	const want = "883e17a4f5c0344f8171fcfbc282a70e179491dab5d4ce307f6f53d7354f4150"
	dir := t.TempDir()
	writeSecretsTree(t, dir)
	must(t, filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir():
			return chmod(name, 0o750)
		default:
			return os.Chtimes(name, time.Time{}, time.Date(2001, 2, 3, 4, 5, 6, 789, time.UTC)) //nolint:gosec // nobody else uses the test directory
		}
	}))

	r, err := os.Open(create(t, dir).Path)
	must(t, err)
	defer func() { _ = r.Close() }()
	decompressor, err := zstd.NewReader(r)
	must(t, err)
	defer decompressor.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, decompressor)
	must(t, err)
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		t.Errorf("SHA-256 of the tar stream = %s, want %s", got, want)
	}
}

func TestSecretsPatterns(t *testing.T) {
	dir := t.TempDir()
	writeSecretsTree(t, dir)
	must(t, os.Symlink(".env", filepath.Join(dir, "link")))
	must(t, os.Symlink("config", filepath.Join(dir, "link.key")))
	archived := func(patterns []string) []string {
		file, err := archive.Create(t.Context(), dir, t.TempDir(), archive.Options{Patterns: patterns})
		must(t, err)
		return tree(t, extract(t, file))
	}

	kept := []string{
		".docker", ".docker/daemon.json", ".env.dist", ".env.example", ".env.sample", ".env.sample/file",
		".kube", ".kube/cache", ".kube/cache/config", "cacert.pem", "config", "hard", "link",
		"src", "src/.env.template", "src/main.go", "sub", "sub/.docker", "sub/.kube", "venv",
	}
	want := slices.DeleteFunc(tree(t, dir), func(line string) bool {
		return !slices.ContainsFunc(kept, func(name string) bool { return strings.HasPrefix(line, strconv.Quote(name)+" ") })
	})
	got := archived(archive.SecretsPatterns())
	if !slices.Equal(got, want) || len(want) != len(kept) {
		t.Errorf("archived:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The tree only proves something about rules that it has an example for.
	for i, rule := range archive.SecretsPatterns() {
		if slices.Equal(archived(slices.Delete(archive.SecretsPatterns(), i, i+1)), got) {
			t.Errorf("no file depends on rule %q", rule)
		}
	}
}
