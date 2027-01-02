package objstate

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/illumination-k/hakoniwa"
)

// instanceKey is where a bucket says whose it is. It cannot collide with a
// namespace, which never has an underscore.
const instanceKey = hakoniwa.InternalPrefix + "instance.json"

const instanceFormat = "hakoniwa.instance/v1"

// ErrWrongInstance reports a bucket that belongs to another installation.
var ErrWrongInstance = errors.New("objstate: bucket belongs to another instance")

// instancePattern is what Kubernetes accepts as the value of a label.
var instancePattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]{0,61}[a-zA-Z0-9])?$`)

type instance struct {
	Format     string `json:"format"`
	InstanceID string `json:"instance_id"`
}

// Instance returns the ID of the installation that the bucket belongs to. The
// first call for a bucket decides it: it is want, or random if want is empty.
// Afterwards any other want fails with ErrWrongInstance.
func (s *Store) Instance(ctx context.Context, want string) (string, error) {
	if want != "" && !instancePattern.MatchString(want) {
		return "", fmt.Errorf("%w: instance ID %q", hakoniwa.ErrInvalidArgument, want)
	}
	id, err := s.readInstance(ctx)
	if errors.Is(err, hakoniwa.ErrNotFound) {
		if id, err = s.createInstance(ctx, want); errors.Is(err, hakoniwa.ErrConflict) {
			id, err = s.readInstance(ctx) // another server was faster
		}
	}
	if err != nil {
		return "", fmt.Errorf("instance of the bucket: %w", err)
	}
	if want != "" && id != want {
		return "", fmt.Errorf("%w: it is %q, not %q", ErrWrongInstance, id, want)
	}
	return id, nil
}

func (s *Store) readInstance(ctx context.Context) (string, error) {
	var stored instance
	if err := s.read(ctx, "", instanceKey, &stored); err != nil {
		return "", err
	}
	if stored.Format != instanceFormat || !instancePattern.MatchString(stored.InstanceID) {
		return "", fmt.Errorf("%s: unsupported format %q or malformed ID", instanceKey, stored.Format)
	}
	return stored.InstanceID, nil
}

func (s *Store) createInstance(ctx context.Context, id string) (string, error) {
	if id == "" {
		id = strings.ToLower(rand.Text())
	}
	body, err := json.Marshal(instance{Format: instanceFormat, InstanceID: id})
	if err != nil {
		return "", err
	}
	return id, s.bucket.Create(ctx, instanceKey, body)
}
