// Package archive turns a workspace into a generation archive (tar+zstd) and
// back.
//
// Entries are named relative to the workspace's parent, as in "workspace/a/b".
// Only regular files, directories and symlinks are kept; FIFOs, sockets and
// devices are left out. Ownership, xattrs, setuid-like bits and the times of
// directories and symlinks are not kept either.
package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
)

// Root is the first path element of every entry.
const Root = "workspace"

var (
	// ErrTooLarge reports that the uncompressed archive exceeds the limit.
	// Create and Extract measure the same thing, the whole tar stream, so what
	// was created under a limit can be extracted under it.
	ErrTooLarge = errors.New("archive: uncompressed size exceeds the limit")

	// ErrInvalid reports an archive that is damaged or that Create would never
	// produce, such as one trying to write outside the destination.
	ErrInvalid = errors.New("archive: invalid archive")
)

// ExcludeSet names the exclusion rules below in manifests.
const ExcludeSet = "secrets"

// excludePatterns match the last elements of a path, as many as the pattern
// has, at any depth. What they match is not archived and therefore missing
// after a restore. Certificates (*.pem) are deliberately not listed: programs
// break without them, as with cacert.pem in a Python virtual environment.
var excludePatterns = []string{
	".env", ".env.*",
	"*.key", "*.p12", "*.pfx",
	"id_rsa*", "id_ed25519*", "id_ecdsa*", "id_dsa*",
	".envrc", ".netrc", ".git-credentials", ".npmrc", ".pypirc",
	".kube/config", ".docker/config.json",
	// Directories, left out with everything in them.
	".ssh", ".gnupg", ".aws", ".azure",
}

// includeNames are exceptions: templates that are meant to be shared.
var includeNames = []string{".env.example", ".env.sample", ".env.template", ".env.dist"}

// excluded takes a path relative to the workspace.
func excluded(rel string) bool {
	dir, name := path.Split(rel)
	if slices.Contains(includeNames, name) {
		return false
	}
	withParent := path.Join(path.Base(dir), name)
	for _, pattern := range excludePatterns {
		subject := name
		if strings.Contains(pattern, "/") {
			subject = withParent
		}
		if ok, _ := path.Match(pattern, subject); ok {
			return true
		}
	}
	return false
}

// entryPath returns the path of an entry relative to the workspace.
func entryPath(name string) (string, error) {
	rel, ok := strings.CutPrefix(name, Root+"/")
	if !ok || rel == "." || path.Clean(rel) != rel || rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
		return "", fmt.Errorf("%w: entry name %q", ErrInvalid, name)
	}
	return rel, nil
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

// limitWriter fails with ErrTooLarge once more than left bytes are written.
type limitWriter struct {
	w    io.Writer
	left int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.left -= int64(len(p)); l.left < 0 {
		return 0, ErrTooLarge
	}
	return l.w.Write(p)
}

// limitReader fails with ErrTooLarge once more than left bytes are read.
type limitReader struct {
	r    io.Reader
	left int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if l.left -= int64(n); l.left < 0 {
		return 0, ErrTooLarge
	}
	return n, err
}
