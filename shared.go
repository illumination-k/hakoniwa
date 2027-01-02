package hakoniwa

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

// SharedConfig describes what happens to the /shared/session of destroyed
// sessions. Once all other data of an incarnation is gone, a janitor uploads a
// snapshot of its directory and empties it.
//
// States must also have the methods CreateRecord and GetRecord of objstate.Store,
// with its records in the same bucket as Objects, and Runtime those of kube.Runtime
// for janitors. They are not part of the interfaces, as nothing else needs them.
type SharedConfig struct {
	// SweepInterval is how often the janitors run. With 0 they never do, and
	// directories stay. Snapshots expire all the same.
	SweepInterval time.Duration
	// SnapshotBytes limits the uncompressed size of a snapshot (2 GiB). A larger
	// directory is left alone. Limits.WorkspaceFiles applies too.
	SnapshotBytes int64
	// Parallel is how many janitors work at once, each for one namespace (2).
	Parallel int
	// MaxAttempts is after how many failures a directory is left alone (5). Those of
	// the infrastructure do not count: a janitor that does not start, or I/O errors
	// of the volume.
	MaxAttempts int

	states   recordStore
	janitors janitorRuntime
}

// recordStore is what States needs for SharedConfig.
type recordStore interface {
	// CreateRecord returns ErrConflict if key exists.
	CreateRecord(ctx context.Context, key string, body []byte) error
	// GetRecord returns ErrNotFound if key does not exist.
	GetRecord(ctx context.Context, key string) ([]byte, error)
}

// janitorRuntime is what Runtime needs for SharedConfig. Its other methods also
// take the SandboxRef of a janitor, except that ListSandboxes leaves them out.
type janitorRuntime interface {
	// CreateJanitor returns once the janitor is ready. It fails if the namespace
	// has no usable volume.
	CreateJanitor(ctx context.Context, spec JanitorSpec) (*SandboxRef, error)
	// ListJanitors returns every janitor that still exists.
	ListJanitors(ctx context.Context) ([]*SandboxRef, error)
}

// JanitorSpec describes the janitor of a namespace.
type JanitorSpec struct {
	Namespace string
	// Name is the JanitorName, which all janitors of the namespace share.
	Name string
	// Epoch is different for each janitor, and so is the Token derived from it.
	Epoch int64
	// Token is the PodToken that the janitor must require.
	Token string
	// SubPaths has the SharedSubPath of each directory to sweep. The janitor gets
	// these and nothing else of the volume.
	SubPaths []string
	// SnapshotBytes is the uncompressed size of the largest snapshot. There must
	// be local space for it.
	SnapshotBytes int64
}

// complete returns a copy with the defaults and what it needs of config.
func (c SharedConfig) complete(config Config) (*SharedConfig, error) {
	if c.SweepInterval < 0 || c.SnapshotBytes < 0 || c.Parallel < 0 || c.MaxAttempts < 0 {
		return nil, fmt.Errorf("%w: negative value in Shared", ErrInvalidArgument)
	}
	c.SnapshotBytes = cmp.Or(c.SnapshotBytes, 2<<30)
	c.Parallel = cmp.Or(c.Parallel, 2)
	c.MaxAttempts = cmp.Or(c.MaxAttempts, 5)
	var ok bool
	if c.states, ok = config.States.(recordStore); !ok {
		return nil, fmt.Errorf("%w: Shared needs States with CreateRecord and GetRecord", ErrInvalidArgument)
	}
	if c.janitors, ok = config.Runtime.(janitorRuntime); !ok {
		return nil, fmt.Errorf("%w: Shared needs a Runtime with janitors", ErrInvalidArgument)
	}
	return &c, nil
}

// InternalPrefix is where the bucket has what does not belong to one session. It
// cannot collide with a namespace, which never has an underscore.
const InternalPrefix = "_hakoniwa/"

const (
	pendingPrefix  = InternalPrefix + "pending-sweeps/"
	snapshotPrefix = InternalPrefix + "shared-snapshots/"

	archiveSuffix  = ".tar.zst"
	documentSuffix = ".json"
)

// Format identifiers of the documents below InternalPrefix.
const (
	pendingFormat  = "hakoniwa.pending-sweep/v1"
	attemptFormat  = "hakoniwa.sweep-attempt/v1"
	snapshotFormat = "hakoniwa.shared-snapshot/v1"
)

// sharedName identifies what one incarnation has on the shared volume.
type sharedName struct{ namespace, key, incarnation string }

func (n sharedName) path() string { return n.namespace + "/" + n.key + "/" + n.incarnation }

// pendingKey is the record that the directory has to be swept. attemptsPrefix has
// one object for each failure, and deadLetterKey exists once it is given up.
func (n sharedName) pendingKey() string     { return pendingPrefix + n.path() + documentSuffix }
func (n sharedName) attemptsPrefix() string { return pendingPrefix + n.path() + "/" }
func (n sharedName) deadLetterKey() string  { return n.attemptsPrefix() + "dead-letter.json" }

// metadataKey is the commit record of the snapshot. It tells which archive counts.
func (n sharedName) metadataKey() string { return snapshotPrefix + n.path() + documentSuffix }

// archivePrefix is what all archives of the directory start with, and archiveKey
// where one attempt uploads its own. To find the snapshot use
// snapshotMetadata.ArchivePath instead.
func (n sharedName) archivePrefix() string { return snapshotPrefix + n.path() + "-" }

func (n sharedName) archiveKey(opID string) string { return n.archivePrefix() + opID + archiveSuffix }

// snapshotOf returns what the archive at key has in common with its metadataKey.
// Incarnations have hyphens, but no underscore.
func snapshotOf(key string) string {
	dir, file := path.Split(key)
	incarnation, _, _ := strings.Cut(file, "-"+opIDPrefix)
	return dir + incarnation
}

var (
	sessionKeyPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	incarnationPattern = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
)

// parseSharedName is the inverse of path.
func parseSharedName(path string) (sharedName, bool) {
	parts := strings.Split(path, "/")
	if len(parts) != 3 {
		return sharedName{}, false
	}
	n := sharedName{parts[0], parts[1], parts[2]}
	return n, ValidateNamespace(n.namespace) == nil && sessionKeyPattern.MatchString(n.key) && incarnationPattern.MatchString(n.incarnation)
}

// pendingSweep is written before a session ends and deleted once its directory is
// empty.
type pendingSweep struct {
	Format      string    `json:"format"`
	Namespace   string    `json:"namespace"`
	SessionID   string    `json:"session_id"`
	SessionKey  string    `json:"session_key"`
	Incarnation string    `json:"incarnation"`
	CreatedAt   time.Time `json:"created_at"`
}

// sweepAttempt records a failure.
type sweepAttempt struct {
	Format    string    `json:"format"`
	Error     string    `json:"error"`
	CreatedAt time.Time `json:"created_at"`
}

// snapshotMetadata is the commit record of a snapshot, as a Manifest is that of a
// generation.
type snapshotMetadata struct {
	Format      string `json:"format"`
	Namespace   string `json:"namespace"`
	SessionID   string `json:"session_id"`
	SessionKey  string `json:"session_key"`
	Incarnation string `json:"incarnation"`
	// OpID identifies the attempt that made the snapshot.
	OpID string `json:"op_id"`
	// ArchivePath is the key of the archive in the bucket.
	ArchivePath     string    `json:"archive_path"`
	SHA256          string    `json:"sha256"`
	Bytes           int64     `json:"bytes"`
	FileCount       int64     `json:"file_count"`
	ExcludesApplied []string  `json:"excludes_applied"`
	CreatedBy       string    `json:"created_by"`
	CreatedAt       time.Time `json:"created_at"`
}

// recordPendingSweep makes sure that the directory of this incarnation is swept
// some time after the session is gone. The record does no harm while the session
// exists, so it can also stay if the session is not destroyed after all.
func (s *session) recordPendingSweep(ctx context.Context) error {
	if s.m.config.Shared == nil {
		return nil
	}
	rec := s.snapshot().rec
	name := sharedName{s.name.namespace, s.key, rec.Incarnation}
	_, err := s.m.createRecord(ctx, name.pendingKey(), pendingSweep{
		Format:      pendingFormat,
		Namespace:   s.name.namespace,
		SessionID:   s.name.id,
		SessionKey:  s.key,
		Incarnation: rec.Incarnation,
		CreatedAt:   s.m.config.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("hakoniwa: record the pending sweep: %w", err)
	}
	return nil
}

// createRecord stores document at key. If there is one already, it returns that
// instead and leaves it.
func (m *Manager) createRecord(ctx context.Context, key string, document any) (existing []byte, err error) {
	body, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	err = m.config.Shared.states.CreateRecord(ctx, key, body)
	if !errors.Is(err, ErrConflict) {
		return nil, err
	}
	// Storage may also refuse while another creation is merely in progress, so
	// only reading it tells that it exists.
	existing, err = m.config.Shared.states.GetRecord(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("create %s: refused, but there is no such object", key)
	}
	return existing, err
}
