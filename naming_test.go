package hakoniwa

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func TestValidateNamespace(t *testing.T) {
	tests := []struct {
		in string
		ok bool
	}{
		{"a", true},
		{"acme-1", true},
		{strings.Repeat("a", 32), true},
		{strings.Repeat("a", 33), false},
		{"", false},
		{"-a", false},
		{"a-", false},
		{"Acme", false},
		{"a/b", false},
		{"a.b", false},
		{"a\n", false},
	}
	for _, tt := range tests {
		checkValidation(t, tt.in, tt.ok, ValidateNamespace(tt.in))
	}
}

func TestValidateSessionID(t *testing.T) {
	tests := []struct {
		in string
		ok bool
	}{
		{"a", true},
		{"Thread-42_x.y", true},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false},
		{"", false},
		{".a", false},
		{"-a", false},
		{"_a", false},
		{"a..b", false},
		{"a.", true},
		{"a/b", false},
		{"a b", false},
		{"a\n", false},
		{"箱庭", false},
	}
	for _, tt := range tests {
		checkValidation(t, tt.in, tt.ok, ValidateSessionID(tt.in))
	}
}

func checkValidation(t *testing.T, in string, ok bool, err error) {
	t.Helper()
	if ok && err != nil {
		t.Errorf("%q: unexpected error %v", in, err)
	}
	if !ok && !errors.Is(err, ErrInvalidID) {
		t.Errorf("%q: error = %v, want ErrInvalidID", in, err)
	}
}

// The expected values were computed independently with sha256sum and openssl.
// They pin the derivation: changing it orphans every running Pod.
func TestDerivations(t *testing.T) {
	key := SessionKey("acme", "thread-42")
	if want := "c39935b5986892be31cfb64c6d750cd6"; key != want {
		t.Errorf("SessionKey = %q, want %q", key, want)
	}
	token := PodToken([]byte("secret"), key, 3)
	if want := "a79042192e8a860c2d9cbedf02c344cd6c0078ac37cf27751d5130115c661a5f"; token != want {
		t.Errorf("PodToken = %q, want %q", token, want)
	}
	if PodToken([]byte("secret"), key, 4) == token {
		t.Error("PodToken does not depend on the epoch")
	}
	if SessionKey("acme", "Thread-42") == key {
		t.Error("SessionKey ignores case")
	}
}

func TestPodNameFitsKubernetesLimit(t *testing.T) {
	key := SessionKey("acme", "thread-42")
	if got, want := PodName(key, 3), "hk-"+key+"-e3"; got != want {
		t.Errorf("PodName = %q, want %q", got, want)
	}
	if got := len(PodName(key, math.MaxInt64)); got > 63 {
		t.Errorf("longest Pod name has %d characters, want at most 63", got)
	}
}

func TestPaths(t *testing.T) {
	tests := []struct{ got, want string }{
		{SessionPrefix("acme", "thread-42"), "acme/s-thread-42/"},
		{StatePath(12), "state/0000000012.json"},
		{ManifestPath(7), "gens/0000000007.json"},
		{ManifestPath(9_999_999_999), "gens/9999999999.json"},
		{ChunkPath(7, "op_1", 2), "gens/0000000007-op_1.0002"},
		{ChunkPath(7, "op_1", maxChunks-1), "gens/0000000007-op_1.9999"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("got %q, want %q", tt.got, tt.want)
		}
	}
}
