package workspace

import (
	"errors"

	"github.com/illumination-k/hakoniwa/archive"
)

// These errors classify failures, to be checked with errors.Is. Any other error
// is a problem of the machine, such as a full disk.
var (
	// ErrBusy reports that another operation, or a holder of Use, is in progress.
	ErrBusy = errors.New("workspace: busy")
	// ErrNotQuiescent reports that Config.Quiesce failed.
	ErrNotQuiescent = errors.New("workspace: not quiescent")
	// ErrInvalidArgument reports an argument that is not acceptable.
	ErrInvalidArgument = errors.New("workspace: invalid argument")
	// ErrNotPrepared reports an Upload of what is not prepared, or not any more.
	ErrNotPrepared = errors.New("workspace: no such prepared snapshot")
	// ErrTooLarge reports that Limits are exceeded.
	ErrTooLarge = errors.New("workspace: limit exceeded")
	// ErrCorrupt reports layers that are not what was announced, or not valid.
	ErrCorrupt = errors.New("workspace: corrupt layer")
	// ErrStorage reports that the transfer from or to the storage failed.
	ErrStorage = errors.New("workspace: transfer failed")
)

// failure is an error of one of the kinds above, with a message of its own.
type failure struct{ kind, err error }

func (f *failure) Error() string   { return f.err.Error() }
func (f *failure) Unwrap() []error { return []error{f.kind, f.err} }

func fail(kind error, message string) error { return &failure{kind, errors.New(message)} }

// classify adds the kind to errors of package archive.
func classify(err error) error {
	// A failed download is not the fault of the archive.
	if f, ok := errors.AsType[*failure](err); ok {
		return f
	}
	switch {
	case errors.Is(err, archive.ErrTooLarge), errors.Is(err, archive.ErrTooManyFiles), errors.Is(err, archive.ErrFileTooLarge):
		return &failure{ErrTooLarge, err}
	case errors.Is(err, archive.ErrInvalid):
		return &failure{ErrCorrupt, err}
	default:
		return err
	}
}
