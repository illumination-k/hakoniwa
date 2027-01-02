package agentboot_test

import (
	"testing"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/fake"
	"github.com/illumination-k/hakoniwa/runtime/agentboot"
)

func TestProbe(t *testing.T) {
	runtime := fake.NewRuntime(t.TempDir())
	t.Cleanup(func() {
		if err := runtime.Close(); err != nil {
			t.Error(err)
		}
	})
	spec := hakoniwa.SandboxSpec{Namespace: "acme", SessionKey: "key", Epoch: 3, Token: "token"}
	ref, err := runtime.CreateSandbox(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	otherEpoch, gone := *ref, *ref
	otherEpoch.Epoch++
	gone.UID = "gone"
	tests := map[string]struct {
		ref   *hakoniwa.SandboxRef
		token string
		ok    bool
	}{
		"same sandbox": {ref, spec.Token, true},
		"other token":  {ref, "other", false},
		"other epoch":  {&otherEpoch, spec.Token, false},
		"unreachable":  {&gone, spec.Token, false},
	}
	for name, tt := range tests {
		if err := agentboot.Probe(t.Context(), runtime, tt.ref, tt.token); (err == nil) != tt.ok {
			t.Errorf("%s: error = %v, want ok %v", name, err, tt.ok)
		}
	}
}
