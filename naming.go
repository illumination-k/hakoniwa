package hakoniwa

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"uuid"
)

var (
	namespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	sessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
)

// ValidateNamespace checks a namespace: 1-32 lowercase alphanumerics or
// hyphens, not starting or ending with a hyphen.
func ValidateNamespace(namespace string) error {
	if !namespacePattern.MatchString(namespace) {
		return fmt.Errorf("%w: namespace %q", ErrInvalidID, namespace)
	}
	return nil
}

// ValidateSessionID checks an external session ID. IDs are case-sensitive and
// never normalized.
func ValidateSessionID(id string) error {
	if !sessionIDPattern.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("%w: session ID %q", ErrInvalidID, id)
	}
	return nil
}

// SessionKey derives the fixed-length key that stands in for the raw session
// ID wherever the raw ID must not appear (Pod names, labels).
func SessionKey(namespace, id string) string {
	sum := sha256.Sum256([]byte(namespace + "/" + id))
	return hex.EncodeToString(sum[:16])
}

// PodName returns the sandbox name for one epoch of a session.
func PodName(sessionKey string, epoch int64) string {
	return "hk-" + sessionKey + "-e" + strconv.FormatInt(epoch, 10)
}

// PodToken derives the token that authenticates requests to one Pod. Being
// derived, it survives coordinator restarts without being stored.
func PodToken(secret []byte, sessionKey string, epoch int64) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(sessionKey + "/" + strconv.FormatInt(epoch, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// JanitorName returns the Pod name of the janitor of a namespace. It also takes the
// place of the session key in its PodToken, which it cannot be mistaken for.
func JanitorName(namespace string) string {
	sum := sha256.Sum256([]byte(namespace))
	return "hk-janitor-" + hex.EncodeToString(sum[:8])
}

// SharedSubPath returns where the volume of a namespace has the /shared/session of
// one incarnation of a session.
func SharedSubPath(sessionKey, incarnation string) string {
	return "sessions/" + sessionKey + "/" + incarnation + "/shared"
}

// SessionPrefix returns the storage prefix of a session. It ends with "/" so
// that listing "a" never matches "ab".
func SessionPrefix(namespace, id string) string {
	return namespace + "/s-" + id + "/"
}

// Paths below are relative to SessionPrefix. Numbers are zero-padded to ten
// digits so that lexical order is numeric order.

// StatePath returns the path of a state record.
func StatePath(rev int64) string {
	return fmt.Sprintf("state/%010d.json", rev)
}

// parseStatePath is the inverse of StatePath.
func parseStatePath(path string) (rev int64, ok bool) {
	if _, err := fmt.Sscanf(path, "state/%d.json", &rev); err != nil {
		return 0, false
	}
	return rev, path == StatePath(rev)
}

// ManifestPath returns the path of a generation's manifest.
func ManifestPath(gen int64) string {
	return fmt.Sprintf("gens/%010d.json", gen)
}

// maxChunks bounds the chunks of a layer, as each costs several requests to the
// storage. At the 512 MiB that agents use, it is enough for 128 GiB. It must not
// exceed what fits the four-digit paths.
const maxChunks = 256

// chunkPattern is for path.Match and matches every ChunkPath.
const chunkPattern = "gens/*.[0-9][0-9][0-9][0-9]"

// ChunkPath returns the path to upload a chunk of a new layer to, counting from
// 0. To find existing chunks use Manifest.Layers instead; the file name is not a
// contract.
func ChunkPath(gen int64, opID string, number int) string {
	return fmt.Sprintf("gens/%010d-%s.%04d", gen, opID, number)
}

const opIDPrefix = "op_"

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
