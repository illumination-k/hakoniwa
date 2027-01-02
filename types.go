package hakoniwa

import (
	"iter"
	"net/http"
	"time"
)

// Format identifiers written into stored documents.
const (
	StateFormat    = "hakoniwa.session/v1"
	ManifestFormat = "hakoniwa.manifest/v1"
)

// Phase is the durable phase of a session.
type Phase string

// Session phases.
const (
	PhaseActive    Phase = "ACTIVE"
	PhaseSuspended Phase = "SUSPENDED"
	PhaseDestroyed Phase = "DESTROYED"
	PhasePurging   Phase = "PURGING"
)

// SessionRecord is one revision of a session's durable state. Records are
// append-only; the highest Rev is the truth.
type SessionRecord struct {
	Format    string `json:"format"`
	Rev       int64  `json:"rev"`
	Namespace string `json:"namespace"`
	SessionID string `json:"session_id"`
	// Incarnation identifies the data lineage. It changes when a session is
	// recreated after a complete deletion.
	Incarnation string `json:"incarnation"`
	Phase       Phase  `json:"phase"`
	Reason      string `json:"reason,omitempty"`
	// Clean tells whether a suspended session is known to have lost no
	// changes. It is nil while the session is active.
	Clean *bool `json:"clean"`
	// EpochIssued is recorded before a Pod of that epoch is created.
	// EpochActive names the only Pod that is authoritative.
	EpochIssued        int64             `json:"epoch_issued"`
	EpochActive        int64             `json:"epoch_active"`
	HeadBase           HeadBase          `json:"head_base"`
	Spec               SessionSpec       `json:"spec"`
	Labels             map[string]string `json:"labels,omitempty"`
	IdleTimeoutSeconds int64             `json:"idle_timeout_seconds"`
	CreatedAt          time.Time         `json:"created_at"`
	SuspendedAt        *time.Time        `json:"suspended_at"`
	DestroyedAt        *time.Time        `json:"destroyed_at"`
	RetainUntil        *time.Time        `json:"retain_until"`
	// OpID identifies the operation that wrote the record. It lets a writer
	// recognize its own write when the response was lost.
	OpID   string `json:"op_id"`
	Writer string `json:"writer"`
}

// SessionSpec is the part of a session that is immutable for an incarnation.
type SessionSpec struct {
	Template string `json:"template"`
	// Env is stored in plain text and must not contain secrets.
	Env map[string]string `json:"env,omitempty"`
}

// GenerationKind tells why a generation was created.
type GenerationKind string

// Generation kinds, in eviction order.
const (
	KindAuto       GenerationKind = "auto"
	KindPreRestore GenerationKind = "pre_restore"
	KindManual     GenerationKind = "manual"
)

// Manifest is the commit record of a generation: the generation exists if and
// only if its manifest does.
type Manifest struct {
	Format      string         `json:"format"`
	Namespace   string         `json:"namespace"`
	SessionID   string         `json:"session_id"`
	Incarnation string         `json:"incarnation"`
	Gen         int64          `json:"gen"`
	ParentGen   int64          `json:"parent_gen"`
	Epoch       int64          `json:"epoch"`
	OpID        string         `json:"op_id"`
	Kind        GenerationKind `json:"kind"`
	Label       *string        `json:"label"`
	// Layers are all that a restore needs, oldest first. Each has what changed
	// since the ones below. Generations share layers, but do not refer to each
	// other.
	Layers    []Layer         `json:"layers"`
	Content   ManifestContent `json:"content"`
	CreatedAt time.Time       `json:"created_at"`
}

// Bytes returns the size of all layers, including those that other generations
// have, too. So the sum over generations is not what is stored, and not what
// Limits.GenerationBytes limits: both have shared chunks once.
func (m *Manifest) Bytes() int64 {
	var size int64
	for chunk := range m.chunks() {
		size += chunk.Bytes
	}
	return size
}

func (m *Manifest) chunks() iter.Seq[Chunk] {
	return func(yield func(Chunk) bool) {
		for _, layer := range m.Layers {
			for _, chunk := range layer.Chunks {
				if !yield(chunk) {
					return
				}
			}
		}
	}
}

// Layer is an archive, as made by package archive.
type Layer struct {
	// Chunks are the archive when put together in this order.
	Chunks []Chunk `json:"chunks"`
}

// Chunk locates and identifies an object with a part of a layer.
type Chunk struct {
	// Path is relative to SessionPrefix.
	Path string `json:"path"`
	// SHA256 is lowercase hex.
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// ManifestContent summarizes what a generation contains.
type ManifestContent struct {
	Roots           []string `json:"roots"`
	FileCount       int64    `json:"file_count"`
	ExcludesApplied []string `json:"excludes_applied"`
}

// ObjectInfo describes a stored object.
type ObjectInfo struct {
	Key  string
	Size int64
	// SHA256 is the checksum the storage itself verified on upload. It is nil
	// when unavailable: always for List, and for stores that do not verify
	// SHA-256. A checksum merely claimed by the uploader must not appear here.
	SHA256       []byte
	LastModified time.Time
}

// PresignedRequest is an upload that its holder can perform without storage
// credentials.
type PresignedRequest struct {
	URL string
	// SignedHeaders must be sent exactly as given. Content-Length is included
	// when signed; Host is not, because the URL implies it.
	SignedHeaders http.Header
}

// SandboxSpec describes the sandbox to create for one epoch of a session.
type SandboxSpec struct {
	Namespace  string
	SessionKey string
	// Incarnation separates what sessions with the same key, one after the other,
	// have on the shared volume. Without that volume it has no effect.
	Incarnation string
	Epoch       int64
	Template    string
	Env         map[string]string
	// Token is the PodToken the in-sandbox agent must require.
	Token string
}

// SandboxRef identifies an existing sandbox.
type SandboxRef struct {
	Namespace  string
	SessionKey string
	Epoch      int64
	// Name and UID identify the underlying resource. Deletion must match the
	// UID so that a recreated resource of the same name is left alone.
	Name string
	UID  string
	// Address is where the in-sandbox agent listens, such as the Pod IP.
	Address   string
	CreatedAt time.Time
	// SharedSubPath is the SharedSubPath that the sandbox has mounted, if any.
	SharedSubPath string
	// Stopped means that the sandbox has ended and its contents are lost. All
	// that is left to do is to delete it.
	Stopped bool
}
