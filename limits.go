package hakoniwa

import (
	"cmp"
	"time"
)

// Limits bounds what sessions may use. Zero fields take the defaults.
type Limits struct {
	// WorkspaceBytes limits the size of all files together, and of what a
	// checkpoint stores of them, before compression (16 GiB). The volumes of the
	// Runtime must have room for more than that.
	WorkspaceBytes int64
	// WorkspaceFiles limits the entries of a checkpoint: files, directories,
	// symlinks and hard links (1,000,000). ManifestContent.FileCount does not count
	// directories, but each of them costs as much as an empty file. It is a sanity bound against runaway programs and crafted
	// archives, not meant to be reached in practice: even several large
	// node_modules have some 100,000 files. WorkspaceBytes alone would allow about
	// 32 million empty entries (16 GiB in tar headers of 512 bytes), each of which
	// costs an inode on the node and memory in the agent.
	WorkspaceFiles int64
	// Generations (50) and GenerationBytes (50 GiB) limit what is kept per
	// session. Older generations are deleted to stay below them. What several
	// generations share counts once. A single one can have up to twice the size
	// of the workspace, and a new one may share nothing with those before, so
	// GenerationBytes should be three times WorkspaceBytes or more. A checkpoint
	// that alone exceeds it fails with ErrQuotaExceeded.
	Generations     int
	GenerationBytes int64

	// Sandboxes limits how many sessions of a namespace may have a running
	// sandbox (20). It applies whenever a sandbox is started, also to resume or
	// restore a session. Replacing the sandbox of a session counts as one.
	Sandboxes int
	// SandboxLifetime (24 h) is when a session is suspended even if it is in
	// use. It must be shorter than any deadline of the Runtime, which would not
	// save anything.
	SandboxLifetime time.Duration
	// MinIdleTimeout is the shortest idle timeout a session may have (300 s).
	MinIdleTimeout time.Duration

	// StartTimeout limits the creation of a sandbox (120 s),
	// CheckpointTimeout (900 s) and RestoreTimeout (900 s) the transfers.
	StartTimeout      time.Duration
	CheckpointTimeout time.Duration
	RestoreTimeout    time.Duration
}

// WithDefaults returns the limits that apply.
func (l Limits) WithDefaults() Limits {
	return Limits{
		WorkspaceBytes:    cmp.Or(l.WorkspaceBytes, 16<<30),
		WorkspaceFiles:    cmp.Or(l.WorkspaceFiles, 1_000_000),
		Generations:       cmp.Or(l.Generations, 50),
		GenerationBytes:   cmp.Or(l.GenerationBytes, 50<<30),
		Sandboxes:         cmp.Or(l.Sandboxes, 20),
		SandboxLifetime:   cmp.Or(l.SandboxLifetime, 24*time.Hour),
		MinIdleTimeout:    cmp.Or(l.MinIdleTimeout, 300*time.Second),
		StartTimeout:      cmp.Or(l.StartTimeout, 120*time.Second),
		CheckpointTimeout: cmp.Or(l.CheckpointTimeout, 900*time.Second),
		RestoreTimeout:    cmp.Or(l.RestoreTimeout, 900*time.Second),
	}
}

// Limits that are part of how the operations are defined.
const (
	// MaxRetention is the longest time that data is kept after Destroy.
	MaxRetention = 7 * 24 * time.Hour

	maxLabelLength = 64

	// Labels and the environment are part of every state record. Bytes are those
	// of names and values together.
	maxEnvCount   = 256
	maxEnvBytes   = 32 << 10
	maxLabelCount = 16
	maxLabelBytes = 4 << 10

	defaultIdleTimeoutSeconds = 1800
	maxIdleTimeoutSeconds     = 14400

	// suspendRetryInterval is the pause after a sandbox could not be reclaimed.
	suspendRetryInterval = 5 * time.Minute
	// revisionRetention is how long superseded state records are kept.
	revisionRetention = 24 * time.Hour
	// chunkGrace is how old a chunk without a manifest must be to count as
	// garbage. The manifest is normally written right after the upload.
	chunkGrace = 24 * time.Hour
	// archiveGrace is the same for the archive of a snapshot without metadata.
	archiveGrace = 24 * time.Hour
	// orphanGrace is how long a sandbox without a state record is left alone
	// after it was first seen, and orphanAlarm how many of them are suspicious if
	// they are also the majority.
	orphanGrace = 10 * time.Minute
	orphanAlarm = 5

	// presignMargin is how much longer a presigned request is valid than the
	// operation that uses it may take.
	presignMargin = 5 * time.Minute
	// statusTimeout limits asking an agent once what it is doing. An agent that
	// an earlier Manager left behind is asked every takeoverInterval, and after
	// takeoverTimeout its sandbox counts as lost.
	statusTimeout    = 5 * time.Second
	takeoverInterval = time.Second
	takeoverTimeout  = time.Minute
	// cleanupTimeout limits cleaning up, which goes on after a timeout.
	cleanupTimeout = 30 * time.Second
	// execMargin is for stopping processes and returning the output.
	execMargin = time.Minute
	// destroyTimeout is enough to delete many chunks.
	destroyTimeout = 5 * time.Minute
)
