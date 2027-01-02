package hakoniwa

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"uuid"
)

// maxNumber is the largest number that fits the ten-digit paths.
const maxNumber = 9_999_999_999

const opIDPrefix = "op_"

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// newID returns a new ID. IDs sort by their time of creation, which is only
// meant for reading logs: the order of anything durable is that of its number.
func newID(prefix string) string { return prefix + uuid.NewV7().String() }

// validateNewID checks that id has the form that newID gives it.
func validateNewID(prefix, id string) error {
	text, ok := strings.CutPrefix(id, prefix)
	parsed, err := uuid.Parse(text)
	// Parse accepts other notations of a UUID, too. The version is the upper half
	// of byte 6.
	if !ok || err != nil || parsed.String() != text || parsed[6]>>4 != 7 {
		return fmt.Errorf("%q is not a version 7 UUID with prefix %q", id, prefix)
	}
	return nil
}

// Validate checks everything about a manifest that can be told from itself.
// Stores have to call it before they write a manifest, as it can never be
// corrected, and after they have read one.
func (m *Manifest) Validate() error {
	if m.Format != ManifestFormat {
		return fmt.Errorf("unsupported format %q", m.Format)
	}
	if err := validateOwner(m.Namespace, m.SessionID, m.Incarnation, m.OpID); err != nil {
		return err
	}
	switch {
	case m.Gen < 1 || m.Gen > maxNumber:
		return fmt.Errorf("gen %d is out of range", m.Gen)
	case m.ParentGen < 0 || m.ParentGen >= m.Gen:
		return fmt.Errorf("parent_gen %d is not before gen %d", m.ParentGen, m.Gen)
	case m.Epoch < 1:
		return fmt.Errorf("epoch %d is out of range", m.Epoch)
	case m.Kind != KindAuto && m.Kind != KindPreRestore && m.Kind != KindManual:
		return fmt.Errorf("unknown kind %q", m.Kind)
	case !fs.ValidPath(m.Archive.Path) || m.Archive.Path == ".":
		return fmt.Errorf("malformed archive path %q", m.Archive.Path)
	case !sha256Pattern.MatchString(m.Archive.SHA256):
		return fmt.Errorf("malformed archive SHA-256 %q", m.Archive.SHA256)
	case m.Archive.Bytes < 1:
		return fmt.Errorf("archive has %d bytes", m.Archive.Bytes)
	case m.Content.FileCount < 0:
		return fmt.Errorf("file_count %d is negative", m.Content.FileCount)
	case m.CreatedAt.IsZero():
		return errors.New("created_at is missing")
	}
	return nil
}

// Validate checks everything about a state record that can be told from itself.
// Stores have to call it like Manifest.Validate.
func (r *SessionRecord) Validate() error {
	if r.Format != StateFormat {
		return fmt.Errorf("unsupported format %q", r.Format)
	}
	if err := validateOwner(r.Namespace, r.SessionID, r.Incarnation, r.OpID); err != nil {
		return err
	}
	switch r.Phase {
	case PhaseActive, PhaseSuspended, PhaseDestroyed, PhasePurging:
	default:
		return fmt.Errorf("unknown phase %q", r.Phase)
	}
	switch {
	case r.Rev < 1 || r.Rev > maxNumber:
		return fmt.Errorf("rev %d is out of range", r.Rev)
	case r.EpochActive < 0 || r.EpochActive > r.EpochIssued:
		return fmt.Errorf("epoch_active %d was never issued, the last is %d", r.EpochActive, r.EpochIssued)
	case r.HeadBase.Gen < 0 || r.HeadBase.Gen > r.HeadBase.MaxGen:
		return fmt.Errorf("head_base has gen %d above max_gen %d", r.HeadBase.Gen, r.HeadBase.MaxGen)
	case r.CreatedAt.IsZero():
		return errors.New("created_at is missing")
	}
	return nil
}

// validateOwner does not put the session ID into errors, as they are logged.
func validateOwner(namespace, sessionID, incarnation, opID string) error {
	if ValidateNamespace(namespace) != nil {
		return errors.New("malformed namespace")
	}
	if ValidateSessionID(sessionID) != nil {
		return errors.New("malformed session_id")
	}
	if err := validateNewID("", incarnation); err != nil {
		return fmt.Errorf("incarnation: %w", err)
	}
	if err := validateNewID(opIDPrefix, opID); err != nil {
		return fmt.Errorf("op_id: %w", err)
	}
	return nil
}
