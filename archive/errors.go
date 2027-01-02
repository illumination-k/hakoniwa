package archive

import (
	"errors"
	"fmt"
	"path"
)

// These errors classify failures, to be checked with errors.Is. The details are
// in the types behind them, to be taken with errors.As: [LimitError] for the
// first three, [InvalidError] for ErrInvalid and [PatternError] for
// path.ErrBadPattern. Create and Extract never return the bare values.
var (
	// ErrTooLarge reports that the uncompressed archive exceeds Options.MaxBytes.
	// Create and Extract measure the same thing, the whole tar stream, so what
	// was created under a limit can be extracted under it.
	ErrTooLarge = errors.New("archive: uncompressed size exceeds the limit")

	// ErrTooManyFiles reports more entries, including directories, than
	// Options.MaxFiles.
	ErrTooManyFiles = errors.New("archive: number of files exceeds the limit")

	// ErrFileTooLarge reports a file larger than Options.MaxSingleFile.
	ErrFileTooLarge = errors.New("archive: size of a file exceeds the limit")

	// ErrInvalid reports an archive that is damaged or that Create would never
	// produce, such as one trying to write outside the destination. Create and
	// Extract also return it for negative limits in Options.
	ErrInvalid = errors.New("archive: invalid archive")
)

// LimitKind tells which limit of [Options] a [LimitError] is about.
type LimitKind int

const (
	// LimitBytes is Options.MaxBytes (ErrTooLarge).
	LimitBytes LimitKind = iota + 1
	// LimitFiles is Options.MaxFiles, which counts directories too
	// (ErrTooManyFiles).
	LimitFiles
	// LimitSingleFile is Options.MaxSingleFile (ErrFileTooLarge).
	LimitSingleFile
)

// String names what is limited, as in "number of files".
func (k LimitKind) String() string {
	switch k {
	case LimitBytes:
		return "uncompressed size"
	case LimitFiles:
		return "number of files"
	case LimitSingleFile:
		return "size of a file"
	default:
		return fmt.Sprintf("LimitKind(%d)", int(k))
	}
}

// LimitError reports that a limit of [Options] is exceeded. It matches
// ErrTooLarge, ErrTooManyFiles or ErrFileTooLarge, depending on Kind.
type LimitError struct {
	Kind LimitKind
	// Limit is the limit that was set.
	Limit int64
	// Actual is the value seen when the limit was exceeded, in bytes or entries.
	// As work stops there, the whole tree or archive may have more.
	Actual int64
	// Entry is the name in the archive, as in "workspace/a/b", of the entry that
	// exceeded the limit. It is empty if that happened between entries.
	Entry string
}

func (e *LimitError) Error() string {
	message := fmt.Sprintf("archive: %s exceeds the limit: limit %d, actual %d", e.Kind, e.Limit, e.Actual)
	if e.Entry != "" {
		message += fmt.Sprintf(", entry %q", e.Entry)
	}
	return message
}

// Is matches the sentinel error for Kind.
func (e *LimitError) Is(target error) bool {
	switch e.Kind {
	case LimitBytes:
		return target == ErrTooLarge
	case LimitFiles:
		return target == ErrTooManyFiles
	case LimitSingleFile:
		return target == ErrFileTooLarge
	default:
		return false
	}
}

// InvalidError reports an invalid archive or negative limits in [Options]. It
// matches ErrInvalid.
type InvalidError struct {
	// Entry is the name of the offending entry as the archive has it, but without
	// the trailing slash of directories. So it may be malicious. It is empty if
	// the error is not about a particular entry.
	Entry string
	// Msg tells what is invalid.
	Msg string
	// Err is the cause, or nil.
	Err error
}

func (e *InvalidError) Error() string {
	message := ErrInvalid.Error()
	if e.Entry != "" {
		message += fmt.Sprintf(": entry %q", e.Entry)
	}
	message += ": " + e.Msg
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

// Unwrap returns Err.
func (e *InvalidError) Unwrap() error { return e.Err }

// Is matches ErrInvalid.
func (e *InvalidError) Is(target error) bool { return target == ErrInvalid }

// PatternError reports a bad rule in Options.Patterns. It matches
// path.ErrBadPattern.
type PatternError struct {
	// Pattern is the rule as given, including a leading "!".
	Pattern string
	// Err tells what is wrong with it and wraps path.ErrBadPattern.
	Err error
}

func (e *PatternError) Error() string {
	return fmt.Sprintf("archive: pattern %q: %v", e.Pattern, e.Err)
}

// Unwrap returns Err.
func (e *PatternError) Unwrap() error { return e.Err }

// Is matches path.ErrBadPattern.
func (e *PatternError) Is(target error) bool { return target == path.ErrBadPattern }
