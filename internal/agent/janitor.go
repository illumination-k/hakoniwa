package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"syscall"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
	"github.com/illumination-k/hakoniwa/workspace"
)

// sharedRoot is both the name of the directory that a sandbox mounts, below that
// of its incarnation, and the first path element in its snapshot.
const sharedRoot = "shared"

// The names of directories come from the coordinator, but as they decide what is
// deleted, they are checked here too.
var (
	sessionKeyPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	incarnationPattern = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
)

// JanitorConfig configures a Janitor. All fields are required.
type JanitorConfig struct {
	Credentials agentapi.Credentials
	// SessionsDir has <session key>/<incarnation>/shared for every directory to
	// sweep. Each can be a mount of its own.
	SessionsDir string
	// ArchiveDir holds an archive while it is transferred.
	ArchiveDir string
}

// Janitor snapshots and deletes directories of the shared volume. It decides
// nothing: that a directory is not in use any more, and that its snapshot is
// safe before it is cleared, is up to the coordinator.
//
// Sessions could write anything there, so their files are not trusted: symlinks
// are never followed, and permissions are repaired where they are in the way.
type Janitor struct {
	config JanitorConfig

	busy   sync.Mutex // only for TryLock: requests are refused, not queued
	staged *stagedSnapshot
}

type stagedSnapshot struct {
	dir  agentapi.SharedDir
	file *archive.File
}

// NewJanitor checks config and returns a Janitor.
func NewJanitor(config JanitorConfig) (*Janitor, error) {
	if c := config.Credentials; c.Token == "" || c.SessionKey == "" || c.Epoch < 1 {
		return nil, errors.New("agent: credentials are incomplete")
	}
	for _, dir := range []string{config.SessionsDir, config.ArchiveDir} {
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("agent: directory %q is not an absolute path", dir)
		}
	}
	return &Janitor{config: config}, nil
}

// Handler serves the protocol of a janitor described in package agentapi.
func (j *Janitor) Handler() http.Handler {
	signed := http.NewServeMux()
	// This is how the coordinator finds out that the janitor is up.
	signed.Handle("GET /status", handle(func(context.Context, *http.Request, noBody) (any, error) {
		return agentapi.Status{}, nil
	}))
	signed.Handle("POST /prepare", exclusive(j, func(ctx context.Context, req agentapi.SnapshotRequest) (any, error) {
		resp, err := j.prepare(ctx, req)
		return resp, volumeError(err)
	}))
	signed.Handle("POST /upload", exclusive(j, func(ctx context.Context, req agentapi.SnapshotUploadRequest) (any, error) {
		return struct{}{}, j.upload(ctx, req)
	}))
	signed.Handle("POST /clear", exclusive(j, func(_ context.Context, dir agentapi.SharedDir) (any, error) {
		return struct{}{}, volumeError(j.clear(dir))
	}))
	signed.Handle("POST /discard", exclusive(j, func(context.Context, noBody) (any, error) {
		j.discard()
		return struct{}{}, nil
	}))
	return authenticated(j.config.Credentials, signed)
}

// exclusive runs one request at a time.
func exclusive[Req any](j *Janitor, f func(context.Context, Req) (any, error)) http.Handler {
	return handle(func(ctx context.Context, _ *http.Request, req Req) (any, error) {
		if !j.busy.TryLock() {
			return nil, &agentapi.Error{Status: http.StatusConflict, Code: agentapi.CodeBusy, Message: "another request is in progress"}
		}
		defer j.busy.Unlock()
		return f(ctx, req)
	})
}

// volumeErrors are failures of the storage below a directory, not of what a session
// left in it. 121 is EREMOTEIO, which only Linux has: what its NFS client makes of
// an NFS4ERR_SERVERFAULT.
var volumeErrors = []syscall.Errno{syscall.EIO, syscall.ESTALE, syscall.ETIMEDOUT, syscall.ENOTCONN, 121}

// volumeError marks those with CodeIO and returns all others as they are.
func volumeError(err error) error {
	if errno, ok := errors.AsType[syscall.Errno](err); ok && slices.Contains(volumeErrors, errno) {
		return &agentapi.Error{Status: http.StatusInternalServerError, Code: agentapi.CodeIO, Message: err.Error()}
	}
	return err
}

// prepare archives a directory, which nobody uses any more.
func (j *Janitor) prepare(ctx context.Context, req agentapi.SnapshotRequest) (any, error) {
	shared, err := sharedPath(req.SharedDir)
	if err != nil {
		return nil, err
	}
	if req.MaxBytes <= 0 || req.MaxFiles <= 0 {
		return nil, badRequest("max_bytes and max_files must be positive")
	}
	j.discard()
	root, err := os.OpenRoot(j.config.SessionsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(shared)
	if errors.Is(err, fs.ErrNotExist) {
		return agentapi.SnapshotResponse{Missing: true}, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", shared)
	}
	if err = grantAccess(ctx, root, shared, 0o500, 0o400); err != nil {
		return nil, err
	}
	file, err := archive.Create(ctx, filepath.Join(j.config.SessionsDir, shared), j.config.ArchiveDir, archive.Options{
		Root:     sharedRoot,
		MaxBytes: req.MaxBytes,
		MaxFiles: req.MaxFiles,
		Patterns: archive.SecretsPatterns(),
	})
	if err != nil {
		return nil, archiveError(err)
	}
	j.staged = &stagedSnapshot{dir: req.SharedDir, file: file}
	return agentapi.SnapshotResponse{
		SHA256:          hex.EncodeToString(file.SHA256[:]),
		Bytes:           file.Size,
		FileCount:       file.FileCount,
		ExcludesApplied: []string{excludeSet},
	}, nil
}

// archiveError maps errors of package archive to the protocol.
func archiveError(err error) error {
	switch {
	case errors.Is(err, archive.ErrTooLarge), errors.Is(err, archive.ErrTooManyFiles), errors.Is(err, archive.ErrFileTooLarge):
		return tooLarge(err.Error())
	case errors.Is(err, archive.ErrInvalid):
		return corrupt(err.Error())
	default:
		return err
	}
}

func (j *Janitor) upload(ctx context.Context, req agentapi.SnapshotUploadRequest) error {
	if j.staged == nil || j.staged.dir != req.SharedDir {
		return &agentapi.Error{Status: http.StatusNotFound, Code: agentapi.CodeNotFound, Message: "no such prepared snapshot"}
	}
	file, err := os.Open(j.staged.file.Path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return protocolError(workspace.Put(ctx, io.NewSectionReader(file, 0, j.staged.file.Size), workspace.Target(req.Upload)))
}

func (j *Janitor) discard() {
	if j.staged != nil {
		removeFile(j.staged.file.Path)
		j.staged = nil
	}
}

// clear deletes everything in a directory. The directory itself stays, as it is
// where the volume is mounted. What is left of an earlier attempt does no harm.
func (j *Janitor) clear(dir agentapi.SharedDir) error {
	shared, err := sharedPath(dir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(j.config.SessionsDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if _, err = root.Lstat(shared); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	// Once begun, it goes on without the client.
	if err = grantAccess(context.Background(), root, shared, 0o700, 0); err != nil {
		return err
	}
	children, err := readNames(root, shared)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := root.RemoveAll(path.Join(shared, child)); err != nil {
			return err
		}
	}
	return nil
}

// sharedPath returns the path of dir relative to the sessions.
func sharedPath(dir agentapi.SharedDir) (string, error) {
	if !sessionKeyPattern.MatchString(dir.SessionKey) || !incarnationPattern.MatchString(dir.Incarnation) {
		return "", badRequest("session_key or incarnation is malformed")
	}
	return path.Join(dir.SessionKey, dir.Incarnation, sharedRoot), nil
}

// grantAccess adds permissions of the owner to directories and regular files
// where they are missing, so that a chmod 0 in a sandbox stops neither a
// snapshot nor the deletion.
func grantAccess(ctx context.Context, root *os.Root, name string, dirMode, fileMode fs.FileMode) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	want := fileMode
	switch info.Mode().Type() {
	case fs.ModeDir:
		want = dirMode
	case 0:
	default:
		return nil // above all symlinks, which Chmod would follow
	}
	if mode := info.Mode().Perm(); mode&want != want {
		// The kubelet made the topmost directories, which may belong to somebody
		// else and be accessible all the same. If not, what follows fails.
		if err = root.Chmod(name, mode|want); err != nil && !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	if !info.IsDir() {
		return nil
	}
	children, err := readNames(root, name)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := grantAccess(ctx, root, path.Join(name, child), dirMode, fileMode); err != nil {
			return err
		}
	}
	return nil
}

// readNames returns what is in a directory. fs.ReadDir and fs.WalkDir would refuse
// names that are not UTF-8.
func readNames(root *os.Root, name string) ([]string, error) {
	dir, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	names, err := dir.Readdirnames(-1)
	return names, errors.Join(err, dir.Close())
}
