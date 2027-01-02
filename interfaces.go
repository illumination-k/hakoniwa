package hakoniwa

import (
	"context"
	"net/http"
	"time"
)

// StateStore persists session state and generation metadata. There must be
// only one writer per store at a time; the conditional creates are what
// detects a violation.
//
// Stores set Format and call Validate on what they are about to write and on
// what they have read. They refuse fields that they do not know.
type StateStore interface {
	// LoadState returns the record with the highest Rev, or ErrNotFound.
	LoadState(ctx context.Context, namespace, id string) (*SessionRecord, error)
	// AppendState creates the record at rec.Rev, which the caller sets to the
	// previous Rev + 1. It returns ErrConflict if another operation already
	// wrote that Rev. Repeating a write with the same OpID succeeds.
	AppendState(ctx context.Context, namespace, id string, rec *SessionRecord) error
	// ListNamespaces returns every namespace that has sessions, in ascending
	// order. It may also return some that have none.
	ListNamespaces(ctx context.Context) ([]string, error)
	// ListSessions returns the IDs of all sessions in a namespace, including
	// partially deleted ones, in ascending order.
	ListSessions(ctx context.Context, namespace string) ([]string, error)
	// ListGenerations returns the committed generations in ascending order.
	ListGenerations(ctx context.Context, namespace, id string) ([]*Manifest, error)
	// CommitGeneration creates the manifest of m.Gen. It returns ErrConflict if
	// another operation already committed that generation. Repeating a commit
	// with the same OpID succeeds.
	CommitGeneration(ctx context.Context, namespace, id string, m *Manifest) error
	// DeleteRevisions removes the state records below beforeRev. The record
	// with the highest Rev is always kept, whatever beforeRev says. The Manager
	// tells the age of records by listing SessionPrefix in the ObjectStore, so a
	// store that keeps them elsewhere has to expire old ones by itself.
	DeleteRevisions(ctx context.Context, namespace, id string, beforeRev int64) error
	// DeleteGeneration removes the manifest only. The caller then deletes the
	// chunks that no other generation has through ObjectStore, so a committed
	// generation never lacks any.
	// Deleting a missing generation succeeds.
	DeleteGeneration(ctx context.Context, namespace, id string, gen int64) error
	// DeleteSession removes the manifests and state records of a session, but
	// not its chunks: the caller deletes those beforehand through
	// ObjectStore. The latest state record goes last so that an interrupted
	// deletion can be resumed. Deleting a missing session succeeds.
	DeleteSession(ctx context.Context, namespace, id string) error
}

// ObjectStore holds the chunks of the layers that generations consist of.
type ObjectStore interface {
	// PresignPut authorizes uploading exactly the content identified by sha256
	// and size to key. The storage should reject anything else. A store that
	// cannot must document it and at least refuse to replace an existing
	// object, so that the size checked with Head and the SHA-256 checked on
	// restore stay meaningful.
	PresignPut(ctx context.Context, key string, sha256 []byte, size int64, ttl time.Duration) (*PresignedRequest, error)
	// PresignGet returns a URL to download key.
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
	// Head returns ErrNotFound if key does not exist.
	Head(ctx context.Context, key string) (*ObjectInfo, error)
	// List returns every object under prefix in ascending key order.
	List(ctx context.Context, prefix string) ([]ObjectInfo, error)
	// Delete removes key. Deleting a missing key succeeds.
	Delete(ctx context.Context, key string) error
}

// Runtime runs sandboxes.
type Runtime interface {
	// CreateSandbox returns once the sandbox is ready and its agent healthy.
	CreateSandbox(ctx context.Context, spec SandboxSpec) (*SandboxRef, error)
	// DeleteSandbox succeeds if the sandbox is gone already.
	DeleteSandbox(ctx context.Context, ref *SandboxRef) error
	// ListSandboxes returns every sandbox that still takes up resources, also
	// those that are stopped or were never ready.
	ListSandboxes(ctx context.Context) ([]*SandboxRef, error)
	// AgentClient returns how to reach the in-sandbox agent: a client and the
	// base URL to use with it.
	AgentClient(ref *SandboxRef) (client *http.Client, baseURL string, err error)
}
