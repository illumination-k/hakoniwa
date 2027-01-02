// Package archive turns a directory tree, the workspace, into a deterministic
// tar+zstd archive and back.
//
// [Create] yields the same bytes for the same tree, and archiving what
// [Extract] restored yields them again. So the SHA-256 of an archive tells
// whether a tree changed. Both enforce the same limits of [Options].
//
// [CreateLayer] and [ExtractLayers] do the same with several archives on top of
// each other, each with only what changed since the one before.
//
// Entries are named relative to the workspace's parent, as in "workspace/a/b",
// whatever the directory is called; Options.Root changes the first element. Only regular files, directories and
// symlinks are kept; FIFOs, sockets and devices are left out. Ownership, xattrs,
// setuid-like bits and the times of directories and symlinks are not kept
// either.
//
// Everything else is archived, including secrets, unless Options.Patterns leaves
// it out; see [SecretsPatterns].
//
// Errors are classified with errors.Is: [ErrTooLarge], [ErrTooManyFiles],
// [ErrFileTooLarge], [ErrInvalid] and path.ErrBadPattern. Their details, such as
// the limit and the entry, are taken with errors.As from [LimitError],
// [InvalidError] and [PatternError].
package archive

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"strings"
)

// Root is the first path element of every entry unless Options.Root is set.
const Root = "workspace"

// Options limits what Create archives and Extract unpacks. Zero fields mean no
// limit and nothing left out. Negative limits and a bad Root fail with
// ErrInvalid.
type Options struct {
	// Root is the first path element of every entry. It defaults to the constant
	// Root. Extract refuses archives with another one.
	Root string
	// MaxBytes limits the whole uncompressed tar stream, including headers
	// (ErrTooLarge). With layers it limits the stream of each, and the sum of all
	// file sizes in the workspace.
	MaxBytes int64
	// MaxFiles limits all entries, including directories, as each of them costs
	// an inode and memory (ErrTooManyFiles). File.FileCount is defined
	// differently: it does not count directories.
	MaxFiles int64
	// MaxSingleFile limits the size of each regular file (ErrFileTooLarge).
	MaxSingleFile int64
	// Patterns are ordered rules for what Create leaves out; Extract ignores
	// them. The last rule that matches an entry decides: it is left out, or kept
	// if the rule starts with "!". Entries that no rule matches are kept.
	//
	// The rest of a rule is a pattern of path.Match for the name of the entry, at
	// any depth. A pattern with slashes is for as many last elements of the path
	// as it has, as in ".kube/config". Slashes in a character class do not count
	// and match nothing. For a name that really starts with "!", write "\!".
	//
	// A directory is left out with everything in it, whatever the rules say about
	// its contents.
	Patterns []string
}

// check rejects negative limits, which would be as good as any or none, and
// roots that are not a single path element.
func (o Options) check() error {
	if o.MaxBytes < 0 || o.MaxFiles < 0 || o.MaxSingleFile < 0 {
		return &InvalidError{Msg: "negative limit in Options"}
	}
	if o.Root == "." || o.Root == ".." || strings.ContainsAny(o.Root, "/\x00") {
		return &InvalidError{Msg: fmt.Sprintf("Root %q in Options is not a name", o.Root)}
	}
	return nil
}

// withDefaults replaces "no limit" by a limit that nothing reaches.
func (o Options) withDefaults() Options {
	o.Root = cmp.Or(o.Root, Root)
	o.MaxBytes = cmp.Or(o.MaxBytes, math.MaxInt64)
	o.MaxFiles = cmp.Or(o.MaxFiles, math.MaxInt64)
	o.MaxSingleFile = cmp.Or(o.MaxSingleFile, math.MaxInt64)
	return o
}

// SecretsPatterns returns rules for Options.Patterns that leave out files that
// look like secrets, such as .env and .ssh, but keep templates meant to be
// shared, such as .env.example. Certificates (*.pem) are deliberately not
// listed: programs break without them, as with cacert.pem in a Python virtual
// environment.
func SecretsPatterns() []string {
	return []string{
		".env", ".env.*",
		"*.key", "*.p12", "*.pfx",
		"id_rsa*", "id_ed25519*", "id_ecdsa*", "id_dsa*",
		".envrc", ".netrc", ".git-credentials", ".npmrc", ".pypirc",
		".kube/config", ".docker/config.json",
		// Directories, left out with everything in them.
		".ssh", ".gnupg", ".aws", ".azure",
		// Exceptions, which must come last.
		"!.env.example", "!.env.sample", "!.env.template", "!.env.dist",
	}
}

// checkPatterns rejects patterns that can never match, as ignoring them would
// archive what the caller wants to leave out.
func checkPatterns(patterns []string) error {
	for _, rule := range patterns {
		pattern := strings.TrimPrefix(rule, "!")
		if _, err := path.Match(pattern, ""); err != nil {
			return &PatternError{Pattern: rule, Err: err}
		}
		unmatchable := slices.ContainsFunc(elements(pattern), func(element string) bool {
			return element == "" || element == "." || element == ".."
		})
		if unmatchable {
			return &PatternError{Pattern: rule, Err: fmt.Errorf("%w: empty, . or .. as a path element", path.ErrBadPattern)}
		}
		// No name has a slash. Escaped backslashes do not escape what follows.
		if strings.Contains(strings.ReplaceAll(pattern, `\\`, ""), `\/`) {
			return &PatternError{Pattern: rule, Err: fmt.Errorf("%w: a slash is escaped", path.ErrBadPattern)}
		}
	}
	return nil
}

// elements splits a pattern at the slashes that separate path elements, which
// are those neither escaped nor in a character class.
func elements(pattern string) []string {
	var split []string
	start, inClass := 0, false
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '/':
			if !inClass {
				split = append(split, pattern[start:i])
				start = i + 1
			}
		}
	}
	return append(split, pattern[start:])
}

// excluded takes checked patterns and a path relative to the workspace.
func excluded(patterns []string, rel string) bool {
	names := strings.Split(rel, "/")
	for _, rule := range slices.Backward(patterns) {
		pattern, include := strings.CutPrefix(rule, "!")
		skip := len(names) - len(elements(pattern))
		if skip < 0 {
			continue
		}
		if ok, _ := path.Match(pattern, strings.Join(names[skip:], "/")); ok {
			return !include
		}
	}
	return false
}

// entryPath returns the path of an entry relative to the workspace, or false if
// Create would not give that name to an entry below root.
func entryPath(root, name string) (string, bool) {
	rel, ok := strings.CutPrefix(name, root+"/")
	if !ok || rel == "." || path.Clean(rel) != rel || rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// contextReader makes long copies cancelable.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// limitWriter fails with a LimitError once more than limit bytes are written.
type limitWriter struct {
	w       io.Writer
	kind    LimitKind
	limit   int64
	written int64
	entry   string // what is being written, for the error
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.written += int64(len(p)); l.written > l.limit {
		return 0, &LimitError{Kind: l.kind, Limit: l.limit, Actual: l.written, Entry: l.entry}
	}
	return l.w.Write(p)
}

// limitReader fails with a LimitError once more than limit bytes are read.
type limitReader struct {
	r     io.Reader
	kind  LimitKind
	limit int64
	read  int64
	entry string // what is being read, for the error
}

func (l *limitReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if l.read += int64(n); l.read > l.limit {
		return 0, &LimitError{Kind: l.kind, Limit: l.limit, Actual: l.read, Entry: l.entry}
	}
	return n, err
}
