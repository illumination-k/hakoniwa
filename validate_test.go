package hakoniwa

import (
	"strings"
	"testing"
	"time"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

func TestNewIDs(t *testing.T) {
	t.Parallel()
	var last string
	for range 100 {
		id := newID(opIDPrefix)
		if err := validateNewID(opIDPrefix, id); err != nil {
			t.Fatal(err)
		}
		if id <= last {
			t.Fatalf("%s does not sort after %s", id, last)
		}
		last = id
	}
	const v7 = "0198c2a0-0000-7000-8000-00000000000a"
	for _, id := range []string{
		"", "op_", v7, "op_op_" + v7, "op_" + strings.ToUpper(v7), "op_{" + v7 + "}",
		"op_" + strings.ReplaceAll(v7, "-", ""), "op_f81d4fae-7dec-41d0-a765-00a0c91e6bf6",
	} {
		if validateNewID(opIDPrefix, id) == nil {
			t.Errorf("%q: accepted", id)
		}
	}
}

func TestManifestValidate(t *testing.T) {
	t.Parallel()
	chunk := func(path string) Chunk { return Chunk{Path: path, SHA256: strings.Repeat("0a", 32), Bytes: 1} }
	valid := func() *Manifest {
		return &Manifest{
			Format: ManifestFormat, Namespace: "acme", SessionID: "s1", Incarnation: newID(""),
			Gen: 3, ParentGen: 1, Epoch: 1, OpID: newID(opIDPrefix), Kind: KindAuto,
			Layers: []Layer{
				{Chunks: []Chunk{chunk("gens/x"), chunk("gens/y")}},
				{Chunks: []Chunk{chunk("gens/z")}},
			},
			CreatedAt: time.Unix(1, 0),
		}
	}
	for name, change := range map[string]func(*Manifest){
		"as it is":    func(*Manifest) {},
		"first":       func(m *Manifest) { m.Gen, m.ParentGen = 1, 0 },
		"last":        func(m *Manifest) { m.Gen, m.ParentGen = maxNumber, maxNumber-1 },
		"pre_restore": func(m *Manifest) { m.Kind = KindPreRestore },
		"manual":      func(m *Manifest) { m.Kind = KindManual },
	} {
		m := valid()
		change(m)
		if err := m.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*Manifest){
		"format":              func(m *Manifest) { m.Format = "" },
		"namespace":           func(m *Manifest) { m.Namespace = "" },
		"session":             func(m *Manifest) { m.SessionID = "a/b" },
		"incarnation":         func(m *Manifest) { m.Incarnation = "" },
		"op_id":               func(m *Manifest) { m.OpID = "" },
		"gen 0":               func(m *Manifest) { m.Gen, m.ParentGen = 0, -1 },
		"gen too large":       func(m *Manifest) { m.Gen = maxNumber + 1 },
		"negative parent":     func(m *Manifest) { m.ParentGen = -1 },
		"its own parent":      func(m *Manifest) { m.ParentGen = m.Gen },
		"epoch":               func(m *Manifest) { m.Epoch = 0 },
		"kind":                func(m *Manifest) { m.Kind = "" },
		"no path":             func(m *Manifest) { m.Layers[1].Chunks[0].Path = "" },
		"path to the session": func(m *Manifest) { m.Layers[1].Chunks[0].Path = "." },
		"path outside":        func(m *Manifest) { m.Layers[1].Chunks[0].Path = "../s-other/gens/x" },
		"no hash":             func(m *Manifest) { m.Layers[1].Chunks[0].SHA256 = "" },
		"uppercase hash":      func(m *Manifest) { m.Layers[1].Chunks[0].SHA256 = strings.Repeat("0A", 32) },
		"empty chunk":         func(m *Manifest) { m.Layers[1].Chunks[0].Bytes = 0 },
		"no layers":           func(m *Manifest) { m.Layers = nil },
		"no chunks":           func(m *Manifest) { m.Layers[1].Chunks = nil },
		"the same path twice": func(m *Manifest) { m.Layers[1].Chunks[0].Path = "gens/x" },
		"file_count":          func(m *Manifest) { m.Content.FileCount = -1 },
		"created_at":          func(m *Manifest) { m.CreatedAt = time.Time{} },
	} {
		m := valid()
		change(m)
		if m.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSessionRecordValidate(t *testing.T) {
	t.Parallel()
	valid := func() *SessionRecord {
		return &SessionRecord{
			Format: StateFormat, Namespace: "acme", SessionID: "s1", Incarnation: newID(""),
			Rev: 1, Phase: PhaseActive, OpID: newID(opIDPrefix), CreatedAt: time.Unix(1, 0),
			EpochIssued: 2, EpochActive: 2, HeadBase: HeadBase{Gen: 3, MaxGen: 3},
		}
	}
	for _, phase := range []Phase{PhaseActive, PhaseSuspended, PhaseDestroyed, PhasePurging} {
		r := valid()
		r.Phase = phase
		if err := r.Validate(); err != nil {
			t.Errorf("%s: %v", phase, err)
		}
	}
	for name, change := range map[string]func(*SessionRecord){
		"format":         func(r *SessionRecord) { r.Format = "" },
		"namespace":      func(r *SessionRecord) { r.Namespace = "" },
		"session":        func(r *SessionRecord) { r.SessionID = "" },
		"incarnation":    func(r *SessionRecord) { r.Incarnation = "" },
		"op_id":          func(r *SessionRecord) { r.OpID = "" },
		"phase":          func(r *SessionRecord) { r.Phase = "" },
		"rev 0":          func(r *SessionRecord) { r.Rev = 0 },
		"rev too large":  func(r *SessionRecord) { r.Rev = maxNumber + 1 },
		"negative epoch": func(r *SessionRecord) { r.EpochActive = -1 },
		"unissued epoch": func(r *SessionRecord) { r.EpochActive = 3 },
		"negative head":  func(r *SessionRecord) { r.HeadBase.Gen = -1 },
		"head above max": func(r *SessionRecord) { r.HeadBase.Gen = 4 },
		"created_at":     func(r *SessionRecord) { r.CreatedAt = time.Time{} },
	} {
		r := valid()
		change(r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Two full checkpoints that share nothing must fit, next to what the older one
// of them still refers to.
func TestDefaultLimitsFitTogether(t *testing.T) {
	t.Parallel()
	limits := Limits{}.WithDefaults()
	if limits.GenerationBytes < 3*limits.WorkspaceBytes {
		t.Errorf("generations may have %d bytes, too few for workspaces of %d", limits.GenerationBytes, limits.WorkspaceBytes)
	}
}

func TestStackLimitsChunks(t *testing.T) {
	t.Parallel()
	for count, ok := range map[int]bool{1: true, maxChunks: true, maxChunks + 1: false} {
		_, err := new(Manifest).stack(nil, &agentapi.PrepareResponse{Chunks: make([]agentapi.Chunk, count)})
		if (err == nil) != ok {
			t.Errorf("%d chunks: %v", count, err)
		}
	}
}
