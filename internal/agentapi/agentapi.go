// Package agentapi is the protocol between the coordinator and the agent in a
// sandbox: types, client and request authentication. It is internal and may
// change at any time; both sides are built from the same source. The root
// package uses it, so it depends on the standard library only.
//
// Except for GET /healthz, every request must be signed with [Credentials].
// Failures have a 4xx or 5xx status and an [Error] as the body.
//
//	GET  /healthz                            200 once the agent is up
//	GET  /status                             Status
//	POST /exec                               ExecRequest -> ExecResult
//	GET  /execs/{exec_id}                    ExecResult, possibly still running
//	POST /checkpoints/prepare                PrepareRequest -> PrepareResponse
//	POST /checkpoints/{op_id}/commit-upload  UploadRequest
//	POST /checkpoints/{op_id}/finish         no body
//	POST /restore                            RestoreRequest
package agentapi

import (
	"net/http"
	"regexp"
	"time"
)

// Environment variables that configure the agent. They are not passed on to
// the commands it runs.
const (
	EnvPrefix       = "HK_"
	EnvListenAddr   = EnvPrefix + "LISTEN_ADDR" // default DefaultListenAddr
	EnvPodToken     = EnvPrefix + "POD_TOKEN"
	EnvSessionKey   = EnvPrefix + "SESSION_KEY"
	EnvEpoch        = EnvPrefix + "EPOCH"
	EnvWorkspaceDir = EnvPrefix + "WORKSPACE_DIR"
	EnvTmpDir       = EnvPrefix + "TMP_DIR"
	EnvArchiveDir   = EnvPrefix + "ARCHIVE_DIR"
	// EnvWorkspaceReused is "true" if the workspace may have files of an earlier
	// sandbox.
	EnvWorkspaceReused = EnvPrefix + "WORKSPACE_REUSED"
)

// DefaultListenAddr is where the agent listens unless told otherwise.
const DefaultListenAddr = ":7071"

// Limits that both sides rely on.
const (
	MaxStdinBytes = 1 << 20
	// MaxOutputBytes is how much of the end of stdout and stderr is kept, each.
	MaxOutputBytes = 1 << 20
	// KeptExecs is the number of most recent execs whose results are kept.
	KeptExecs = 32

	DefaultExecTimeout = 300 * time.Second
	MaxExecTimeout     = 1800 * time.Second

	// MaxBodyBytes bounds request and response bodies. It fits an ExecResult
	// with full output, which JSON carries as base64.
	MaxBodyBytes = 4 << 20
)

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// ValidID tells whether id may be used as an exec or operation ID.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ExecRequest runs a command. Repeating a request with the same ExecID never
// runs it again: it waits for and returns the result of the first one.
type ExecRequest struct {
	ExecID string `json:"exec_id"`
	// Command is an argv, not a shell line.
	Command []string `json:"command"`
	// Cwd defaults to the workspace; a relative path is relative to it.
	Cwd   string            `json:"cwd,omitempty"`
	Env   map[string]string `json:"env,omitempty"`
	Stdin []byte            `json:"stdin,omitempty"`
	// TimeoutSeconds defaults to DefaultExecTimeout.
	TimeoutSeconds int64 `json:"timeout_seconds,omitempty"`
}

// Validate returns an *Error if the agent would not accept the request.
func (r *ExecRequest) Validate() error {
	invalid := func(message string) error {
		return &Error{Status: http.StatusBadRequest, Code: CodeBadRequest, Message: message}
	}
	switch {
	case !ValidID(r.ExecID):
		return invalid("exec_id is missing or malformed")
	case len(r.Command) == 0 || r.Command[0] == "":
		return invalid("command is empty")
	case len(r.Stdin) > MaxStdinBytes:
		return &Error{Status: http.StatusRequestEntityTooLarge, Code: CodeTooLarge, Message: "stdin is too large"}
	case r.TimeoutSeconds < 0 || r.TimeoutSeconds > int64(MaxExecTimeout/time.Second):
		return invalid("timeout_seconds is out of range")
	}
	return nil
}

// Timeout returns the time the command may take.
func (r *ExecRequest) Timeout() time.Duration {
	if r.TimeoutSeconds == 0 {
		return DefaultExecTimeout
	}
	return time.Duration(r.TimeoutSeconds) * time.Second
}

// ExecStatus is the state of an exec.
type ExecStatus string

// Exec states. A command that ran to its end is completed whatever its exit
// code; failed means that it was never started.
const (
	ExecRunning   ExecStatus = "running"
	ExecCompleted ExecStatus = "completed"
	ExecTimedOut  ExecStatus = "timed_out"
	ExecFailed    ExecStatus = "failed"
)

// ExecResult describes an exec. Only ExecID, Status and StartedAt are set
// while it is running.
type ExecResult struct {
	ExecID string     `json:"exec_id"`
	Status ExecStatus `json:"status"`
	// ExitCode is set for completed execs. Death by signal n is 128+n.
	ExitCode *int `json:"exit_code"`
	// Error tells why the command could not be started.
	Error           string     `json:"error,omitempty"`
	Stdout          []byte     `json:"stdout,omitempty"`
	Stderr          []byte     `json:"stderr,omitempty"`
	StdoutTruncated bool       `json:"stdout_truncated,omitempty"`
	StderrTruncated bool       `json:"stderr_truncated,omitempty"`
	StartedAt       time.Time  `json:"started_at"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
}

// Status tells what the agent is doing. A new coordinator uses it to find out
// what the previous one left running.
type Status struct {
	// RunningExecID is empty if no exec is running.
	RunningExecID string `json:"running_exec_id"`
	// Checkpointing is set from the start of a checkpoint until it is finished
	// or dropped because another operation started.
	Checkpointing bool `json:"checkpointing"`
}

// PrepareRequest stops leftover processes and archives the workspace. The
// archive is kept until the operation is finished or another operation starts.
type PrepareRequest struct {
	OpID string `json:"op_id"`
	// MaxBytes limits the uncompressed archive.
	MaxBytes int64 `json:"max_bytes"`
	// MaxFiles limits all entries, including directories.
	MaxFiles int64 `json:"max_files"`
}

// PrepareResponse identifies the archive that is ready to be uploaded.
type PrepareResponse struct {
	// SHA256 is lowercase hex.
	SHA256  string         `json:"sha256"`
	Bytes   int64          `json:"bytes"`
	Content ArchiveContent `json:"content"`
	// Empty means that the archive has no entries, not even directories.
	Empty bool `json:"empty"`
}

// ArchiveContent has the fields of hakoniwa.ManifestContent.
type ArchiveContent struct {
	Roots           []string `json:"roots"`
	FileCount       int64    `json:"file_count"`
	ExcludesApplied []string `json:"excludes_applied"`
}

// UploadRequest carries a hakoniwa.PresignedRequest for a prepared archive.
type UploadRequest struct {
	URL     string      `json:"url"`
	Headers http.Header `json:"headers"`
}

// RestoreRequest replaces the contents of the workspace with an archive.
type RestoreRequest struct {
	// URL is a presigned GET.
	URL string `json:"url"`
	// SHA256 (lowercase hex) and Bytes must match the archive.
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
	// MaxBytes limits the uncompressed archive.
	MaxBytes int64 `json:"max_bytes"`
	// MaxFiles limits all entries, including directories.
	MaxFiles int64 `json:"max_files"`
}

// ErrorCode tells failures apart.
type ErrorCode string

// Error codes.
const (
	CodeBadRequest   ErrorCode = "bad_request"
	CodeUnauthorized ErrorCode = "unauthorized"
	CodeNotFound     ErrorCode = "not_found"
	// CodeBusy means that another operation is in progress.
	CodeBusy ErrorCode = "busy"
	// CodeNotQuiescent means that leftover processes could not be stopped.
	CodeNotQuiescent ErrorCode = "not_quiescent"
	// CodeTooLarge means that MaxBytes, MaxFiles or the request size is
	// exceeded.
	CodeTooLarge ErrorCode = "too_large"
	// CodeCorrupt means that an archive is not the one that was announced or
	// is not valid.
	CodeCorrupt ErrorCode = "corrupt"
	// CodeStorage means that the transfer from or to object storage failed.
	CodeStorage  ErrorCode = "storage"
	CodeInternal ErrorCode = "internal"
)

// Error is a failure reported by the agent.
type Error struct {
	// Status is the HTTP status.
	Status  int       `json:"-"`
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

func (e *Error) Error() string { return "agent: " + string(e.Code) + ": " + e.Message }
