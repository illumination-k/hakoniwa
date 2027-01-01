package hakoniwa

import (
	"errors"
	"fmt"
	"time"
)

var (
	// ErrNotFound reports that a session, generation or object does not exist.
	// A missing bucket or container is a misconfiguration and must not be
	// reported as ErrNotFound: it would look like a brand-new session.
	ErrNotFound = errors.New("hakoniwa: not found")

	// ErrConflict reports that a conditional create lost: the key already
	// exists and was written by someone else.
	ErrConflict = errors.New("hakoniwa: conflict")

	// ErrFenced reports that another writer owns the state store. The library
	// stops working but never exits the process; that is the host's decision.
	ErrFenced = errors.New("hakoniwa: fenced by another writer")

	// ErrInvalidID reports a malformed namespace or session ID.
	ErrInvalidID = errors.New("hakoniwa: invalid identifier")

	// ErrInvalidArgument reports any other argument that is not acceptable.
	ErrInvalidArgument = errors.New("hakoniwa: invalid argument")

	// ErrExecNotFound reports that no result is kept for an exec. That does not
	// mean that it never ran.
	ErrExecNotFound = fmt.Errorf("%w: exec", ErrNotFound)

	// ErrGenerationNotFound reports a generation that was never committed or
	// has been deleted.
	ErrGenerationNotFound = fmt.Errorf("%w: generation", ErrNotFound)

	// ErrSessionBusy reports that another operation is in progress.
	ErrSessionBusy = errors.New("hakoniwa: session is busy")

	// ErrSessionSuspended reports an operation that needs a running sandbox.
	// The error is a *SuspendedError.
	ErrSessionSuspended = errors.New("hakoniwa: session is suspended")

	// ErrRollbackRequired reports that resuming would lose changes, which only
	// an explicit Restore may do. The error is a *SuspendedError.
	ErrRollbackRequired = errors.New("hakoniwa: resuming loses changes and requires an explicit restore")

	// ErrSessionDestroyed reports a session whose data is merely retained.
	ErrSessionDestroyed = errors.New("hakoniwa: session is destroyed")

	// ErrSessionPurging reports a session whose data is being deleted.
	ErrSessionPurging = errors.New("hakoniwa: session is being purged")

	// ErrSpecConflict reports an Ensure whose template or environment differs
	// from the existing session.
	ErrSpecConflict = errors.New("hakoniwa: session exists with a different spec")

	// ErrNotQuiescent reports leftover processes that could not be stopped.
	ErrNotQuiescent = errors.New("hakoniwa: sandbox is not quiescent")

	// ErrQuotaExceeded reports that a limit in Limits is exceeded.
	ErrQuotaExceeded = errors.New("hakoniwa: quota exceeded")

	// ErrTooManySandboxes reports that Limits.Sandboxes is reached. It passes
	// when sandboxes of the namespace stop. The error is a
	// *TooManySandboxesError.
	ErrTooManySandboxes = fmt.Errorf("%w: too many running sandboxes", ErrQuotaExceeded)

	// ErrRebuilding reports that the Manager does not know all sandboxes yet.
	ErrRebuilding = errors.New("hakoniwa: still finding out which sandboxes exist")

	// ErrGenerationCorrupt reports an archive that is not what its manifest
	// says.
	ErrGenerationCorrupt = errors.New("hakoniwa: generation is corrupt")

	// ErrSandboxUnavailable reports that a sandbox could not be started or
	// reached. The outcome of the request to it is unknown.
	ErrSandboxUnavailable = errors.New("hakoniwa: sandbox is unavailable")
)

// TooManySandboxesError is an ErrTooManySandboxes with the numbers.
type TooManySandboxesError struct {
	// Limit is Limits.Sandboxes, and Current how many other sessions of the
	// namespace have a sandbox or are about to.
	Limit, Current int
}

func (e *TooManySandboxesError) Error() string {
	return fmt.Sprintf("%v: %d of %d", ErrTooManySandboxes, e.Current, e.Limit)
}

func (e *TooManySandboxesError) Unwrap() error { return ErrTooManySandboxes }

// SuspendedError is an ErrSessionSuspended or ErrRollbackRequired with what the
// caller needs to decide how to go on.
type SuspendedError struct {
	// Err is ErrSessionSuspended or ErrRollbackRequired.
	Err error
	// Reason tells why the session is suspended.
	Reason string
	// Clean tells whether nothing was lost. If so, Ensure resumes the session.
	Clean bool
	// HeadGen is what the session would resume from. HeadCreatedAt is nil if
	// that is the empty workspace.
	HeadGen       int64
	HeadCreatedAt *time.Time
}

func (e *SuspendedError) Error() string {
	return fmt.Sprintf("%v (reason %s, clean %t, head generation %d)", e.Err, e.Reason, e.Clean, e.HeadGen)
}

func (e *SuspendedError) Unwrap() error { return e.Err }
