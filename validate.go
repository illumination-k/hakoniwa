package hakoniwa

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// maxNumber is the largest number that fits the ten-digit paths.
const maxNumber = 9_999_999_999

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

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
	case m.Content.FileCount < 0:
		return fmt.Errorf("file_count %d is negative", m.Content.FileCount)
	case m.CreatedAt.IsZero():
		return errors.New("created_at is missing")
	}
	return m.validateLayers()
}

func (m *Manifest) validateLayers() error {
	if len(m.Layers) == 0 {
		return errors.New("there are no layers")
	}
	if slices.ContainsFunc(m.Layers, func(layer Layer) bool { return len(layer.Chunks) == 0 }) {
		return errors.New("a layer has no chunks")
	}
	paths := map[string]bool{}
	for chunk := range m.chunks() {
		switch {
		case !fs.ValidPath(chunk.Path) || chunk.Path == ".":
			return fmt.Errorf("malformed chunk path %q", chunk.Path)
		case paths[chunk.Path]:
			return fmt.Errorf("chunk %q is there twice", chunk.Path)
		case !sha256Pattern.MatchString(chunk.SHA256):
			return fmt.Errorf("malformed chunk SHA-256 %q", chunk.SHA256)
		case chunk.Bytes < 1:
			return fmt.Errorf("chunk %q has %d bytes", chunk.Path, chunk.Bytes)
		}
		paths[chunk.Path] = true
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

var envNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// validateSize bounds what ends up in every state record.
func validateSize(what string, m map[string]string, maxCount, maxBytes int) error {
	size := 0
	for name, value := range m {
		size += len(name) + len(value)
	}
	if len(m) > maxCount || size > maxBytes {
		return fmt.Errorf("%w: %s has %d entries and %d bytes, the limits are %d and %d", ErrInvalidArgument, what, len(m), size, maxCount, maxBytes)
	}
	return nil
}

// validateEnv refuses what no process could get, and bounds the rest.
func validateEnv(env map[string]string) error {
	if err := validateSize("environment", env, maxEnvCount, maxEnvBytes); err != nil {
		return err
	}
	for name, value := range env {
		if !envNamePattern.MatchString(name) || strings.ContainsRune(value, 0) {
			return fmt.Errorf("%w: environment variable %q", ErrInvalidArgument, name)
		}
	}
	return nil
}

// validateSpecEnv also refuses the variables of the agent. By the time a Runtime
// would notice any of this, the session exists and its spec cannot be changed
// anymore.
func validateSpecEnv(env map[string]string) error {
	for name := range env {
		if strings.HasPrefix(name, agentapi.EnvPrefix) {
			return fmt.Errorf("%w: environment variable %q is reserved", ErrInvalidArgument, name)
		}
	}
	return validateEnv(env)
}
