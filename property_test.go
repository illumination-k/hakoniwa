package hakoniwa_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/proptest"
)

func init() { proptest.SetChecks(40) }

// file is the content of a file, and when it was written last. A file that is
// written again counts as changed even if the content is the same.
type file struct {
	text    string
	written int
}

// files is a workspace by name.
type files map[string]file

func (f files) texts() map[string]string {
	texts := map[string]string{}
	for name, file := range f {
		texts[name] = file.text
	}
	return texts
}

// generation is what the model knows about a generation.
type generation struct {
	kind   hakoniwa.GenerationKind
	label  string
	parent int64
	files  files
	// chunks has the size of each by path. How a workspace is divided into them is
	// not predicted, only what follows from it.
	chunks  map[string]int64
	evicted bool
}

// evictionOrder has the kinds that go first first.
var evictionOrder = []hakoniwa.GenerationKind{hakoniwa.KindAuto, hakoniwa.KindPreRestore, hakoniwa.KindManual}

// idleTimeout is the default, which the sessions here have.
const idleTimeout = 30 * time.Minute

// model predicts one session.
type model struct {
	limits hakoniwa.Limits
	// chunks looks up those of a generation that was just saved.
	chunks func(gen int64) map[string]int64
	// now is how far the clock was advanced. Other times are on the same scale.
	now time.Duration

	state       hakoniwa.State // empty if the session does not exist
	incarnation string
	env         string
	// reason and clean describe a suspended session.
	reason string
	clean  bool
	// retainUntil is set for a destroyed session.
	retainUntil *time.Time
	// gens[i] is generation i; the first one is the empty workspace. Evicted
	// ones stay here, as their numbers are not used again.
	gens []generation
	head int64
	// files is the current workspace, if ready.
	files files
	// writes is how often files were written.
	writes int
	// dirty tells whether the Manager has to assume changes.
	dirty bool
	// started is when the sandbox was, and used when it was last in use.
	started, used time.Duration
}

// reset makes the session one that never existed.
func (m *model) reset() {
	*m = model{limits: m.limits, chunks: m.chunks, now: m.now, gens: []generation{{}}}
}

// start is a new sandbox with the contents of a generation.
func (m *model) start(gen int64) {
	m.state, m.reason, m.clean, m.retainUntil = hakoniwa.StateReady, "", false, nil
	m.started, m.used = m.now, m.now
	m.head, m.files, m.dirty = gen, maps.Clone(m.gens[gen].files), false
	if m.files == nil {
		m.files = files{}
	}
}

// save is a checkpoint that does not evict generation keep.
func (m *model) save(kind hakoniwa.GenerationKind, label string, keep int64) hakoniwa.CheckpointResult {
	m.dirty = false
	if maps.Equal(m.files, m.gens[m.head].files) {
		return hakoniwa.CheckpointResult{Gen: m.head, Unchanged: true}
	}
	m.gens = append(m.gens, generation{kind: kind, label: label, parent: m.head, files: maps.Clone(m.files)})
	m.head = int64(len(m.gens) - 1)
	m.gens[m.head].chunks = m.chunks(m.head)
	return hakoniwa.CheckpointResult{Gen: m.head, Evicted: m.evict(keep)}
}

// kept returns the numbers of the generations that exist, oldest first.
func (m *model) kept() []int64 {
	var gens []int64
	for i, g := range m.gens {
		if i > 0 && !g.evicted {
			gens = append(gens, int64(i))
		}
	}
	return gens
}

// stored returns the size of all chunks of the generations that exist, other than
// without.
func (m *model) stored(without int64) int64 {
	all := map[string]int64{}
	for _, gen := range m.kept() {
		if gen != without {
			maps.Copy(all, m.gens[gen].chunks)
		}
	}
	var size int64
	for _, bytes := range all {
		size += bytes
	}
	return size
}

func (m *model) evict(keep int64) []int64 {
	var evicted []int64
	for {
		gen := m.victim(keep)
		if gen == 0 {
			return evicted
		}
		m.gens[gen].evicted = true
		evicted = append(evicted, gen)
	}
}

// victim returns the next generation to evict, or 0.
func (m *model) victim(keep int64) int64 {
	limits, size := m.limits.WithDefaults(), m.stored(0)
	tooMany := len(m.kept()) > limits.Generations
	if !tooMany && size <= limits.GenerationBytes {
		return 0
	}
	for _, kind := range evictionOrder {
		for _, gen := range m.kept() {
			if m.gens[gen].kind == kind && gen != m.head && gen != keep && (tooMany || m.stored(gen) < size) {
				return gen
			}
		}
	}
	return 0
}

// sweep predicts what a sweep does to a sandbox that is there.
func (m *model) sweep() {
	if m.state != hakoniwa.StateReady {
		return
	}
	reason := ""
	switch {
	case m.now-m.started >= m.limits.SandboxLifetime:
		reason = hakoniwa.ReasonExpired
	case m.now-m.used >= idleTimeout:
		reason = hakoniwa.ReasonIdle
	default:
		return
	}
	m.save(hakoniwa.KindAuto, "", 0)
	m.stop(hakoniwa.StateSuspended, reason, true)
}

// stop is the end of the sandbox.
func (m *model) stop(state hakoniwa.State, reason string, clean bool) {
	m.state, m.reason, m.clean = state, reason, clean
	m.files, m.dirty = nil, false
}

// exists predicts the error of operations that need the data of the session.
func (m *model) exists() error {
	switch m.state {
	case "":
		return hakoniwa.ErrNotFound
	case hakoniwa.StateDestroyed:
		return hakoniwa.ErrSessionDestroyed
	default:
		return nil
	}
}

// ready predicts the error of operations that need a sandbox.
func (m *model) ready() error {
	if m.state == hakoniwa.StateSuspended {
		return hakoniwa.ErrSessionSuspended
	}
	return m.exists()
}

// ensure predicts Ensure.
func (m *model) ensure(env string, reattach bool) (hakoniwa.EnsureOutcome, error) {
	switch {
	case m.state == "":
		m.env = env
		m.start(0)
		return hakoniwa.OutcomeCreated, nil
	case m.state == hakoniwa.StateDestroyed && !reattach:
		return "", hakoniwa.ErrSessionDestroyed
	case m.env != env:
		return "", hakoniwa.ErrSpecConflict
	case m.state == hakoniwa.StateReady:
		m.used = m.now
		return hakoniwa.OutcomeUnchanged, nil
	case m.state == hakoniwa.StateDestroyed:
		m.start(m.head)
		return hakoniwa.OutcomeReattached, nil
	case !m.clean:
		return "", hakoniwa.ErrRollbackRequired
	default:
		m.start(m.head)
		return hakoniwa.OutcomeResumed, nil
	}
}

// machine does the same to a Manager and to the model.
type machine struct {
	*env
	model model
	// incarnations are all that there were.
	incarnations map[string]bool
}

// sentinels has the more specific errors first.
var sentinels = []error{
	hakoniwa.ErrGenerationNotFound, hakoniwa.ErrNotFound, hakoniwa.ErrInvalidArgument, hakoniwa.ErrSpecConflict,
	hakoniwa.ErrSessionSuspended, hakoniwa.ErrRollbackRequired, hakoniwa.ErrSessionDestroyed,
}

// wantExactly tells ErrNotFound from the errors that wrap it, and checks the
// details of a SuspendedError, which some of them have to be.
func (m *machine) wantExactly(err, want error) {
	m.t.Helper()
	got := err
	if i := slices.IndexFunc(sentinels, func(s error) bool { return errors.Is(err, s) }); i >= 0 {
		got = sentinels[i]
	}
	if got != want { //nolint:errorlint // both are sentinels or unexpected
		m.t.Fatalf("error = %v, want %v", err, want)
	}
	if !errors.Is(want, hakoniwa.ErrSessionSuspended) && !errors.Is(want, hakoniwa.ErrRollbackRequired) {
		return
	}
	s, ok := errors.AsType[*hakoniwa.SuspendedError](err)
	if !ok {
		m.t.Fatalf("error = %#v, want a SuspendedError", err)
	}
	if s.Reason != m.model.reason || s.Clean != m.model.clean || s.HeadGen != m.model.head || (s.HeadCreatedAt != nil) != (m.model.head != 0) {
		m.t.Fatalf("details = %+v, want reason %s, clean %t, head %d and its time unless 0", s, m.model.reason, m.model.clean, m.model.head)
	}
}

func (m *machine) wantSaved(got *hakoniwa.CheckpointResult, want hakoniwa.CheckpointResult) {
	m.t.Helper()
	if got == nil || got.Gen != want.Gen || got.Unchanged != want.Unchanged || !slices.Equal(got.Evicted, want.Evicted) {
		m.t.Fatalf("checkpoint = %+v, want %+v", got, want)
	}
}

func (m *machine) ensure(t *rapid.T) {
	env := rapid.SampledFrom([]string{"a", "a", "a", "b"}).Draw(t, "env")
	reattach := rapid.Bool().Draw(t, "reattach")
	r, err := m.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{
		Spec:     hakoniwa.SessionSpec{Env: map[string]string{"SPEC": env}},
		Reattach: reattach,
	})
	outcome, want := m.model.ensure(env, reattach)
	m.wantExactly(err, want)
	if err == nil && r.Outcome != outcome {
		t.Fatalf("outcome = %s, want %s", r.Outcome, outcome)
	}
	if outcome == hakoniwa.OutcomeCreated {
		m.model.incarnation = r.Session.Incarnation
		if m.model.incarnation == "" || m.incarnations[m.model.incarnation] {
			t.Fatalf("incarnation %q is not a new one", m.model.incarnation)
		}
		m.incarnations[m.model.incarnation] = true
	}
}

// touch makes a write out of writing nothing. That it restores the modification
// time must not hide any change.
const touch = ` && touch -t 200001010000 "$1"`

// zeros is large enough for a layer that later ones are put on top of.
var zeros = strings.Repeat("\x00", 3<<20)

// noise does not compress, so generations with it differ in size.
var noise = func() (texts [2]string) {
	for i := range texts {
		for j := range 10 {
			texts[i] += fmt.Sprintf("%x", sha256.Sum256([]byte{byte(i), byte(j)}))
		}
	}
	return texts
}()

// commands are what an exec does to the file $1, given $2, and to the model.
var commands = map[string]struct {
	script string
	apply  func(f map[string]string, name, text string)
}{
	"write":  {`printf %s "$2" > "$1"` + touch, func(f map[string]string, name, text string) { f[name] = text }},
	"append": {`printf %s "$2" >> "$1"` + touch, func(f map[string]string, name, text string) { f[name] += text }},
	"extend": {`truncate -s 3M "$1"` + touch, func(f map[string]string, name, _ string) { f[name] = (f[name] + zeros)[:len(zeros)] }},
	"remove": {`rm -f "$1"`, func(f map[string]string, name, _ string) { delete(f, name) }},
	"read":   {`tail -c 100 "$1"`, func(map[string]string, string, string) {}},
}

func (m *machine) exec(t *rapid.T) {
	command := rapid.SampledFrom([]string{"write", "write", "append", "extend", "remove", "read"}).Draw(t, "command")
	name := rapid.SampledFrom([]string{"a", "b", "c d"}).Draw(t, "name")
	text := rapid.SampledFrom([]string{"", "x", "y\n", noise[0], noise[1]}).Draw(t, "text")
	m.run(t, command, name, text)
}

func (m *machine) run(t *rapid.T, command, name, text string) {
	r, err := m.Exec(t.Context(), ns, id, hakoniwa.ExecRequest{
		// The environment comes from the session, whatever happened to it since.
		Command: []string{"sh", "-c", `echo "$SPEC"; ` + commands[command].script, "sh", name, text},
	})
	m.wantExactly(err, m.model.ready())
	if err != nil {
		return
	}
	content, exists := m.model.files[name]
	if r.Status != hakoniwa.ExecCompleted || (*r.ExitCode == 0) != (command != "read" || exists) {
		t.Fatalf("exec = %+v", r)
	}
	want := m.model.env + "\n"
	if command == "read" {
		want += content.text[max(0, len(content.text)-100):]
	}
	if string(r.Stdout) != want {
		t.Fatalf("output = %.200q, want %.200q", r.Stdout, want)
	}
	texts := m.model.files.texts()
	commands[command].apply(texts, name, text)
	if text, ok := texts[name]; !ok {
		delete(m.model.files, name)
	} else if command != "read" {
		m.model.writes++
		m.model.files[name] = file{text, m.model.writes}
	}
	m.model.dirty, m.model.used = true, m.model.now
}

// outside is a write that the Manager is not told about.
func (m *machine) outside(t *rapid.T) {
	if m.model.state != hakoniwa.StateReady {
		return
	}
	name := rapid.SampledFrom([]string{"a", "b"}).Draw(t, "name")
	text := rapid.SampledFrom([]string{"", "x", noise[0]}).Draw(t, "text")
	m.writeFromOutside(name, text)
	m.model.writes++
	m.model.files[name] = file{text, m.model.writes}
}

func (m *machine) checkpoint(t *rapid.T) {
	label := rapid.SampledFrom([]string{"", "", "one", "two"}).Draw(t, "label")
	r, err := m.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{Label: label})
	m.wantExactly(err, m.model.ready())
	if err != nil {
		return
	}
	kind := hakoniwa.KindAuto
	if label != "" {
		kind = hakoniwa.KindManual
	}
	m.model.used = m.model.now
	m.wantSaved(r, m.model.save(kind, label, 0))
}

func (m *machine) restore(t *rapid.T) {
	// The last one does not exist.
	gen := rapid.Int64Range(hakoniwa.HeadGeneration, int64(len(m.model.gens))).Draw(t, "gen")
	discard := rapid.Bool().Draw(t, "discard")
	r, err := m.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: gen, DiscardCurrent: discard})
	want := m.model.exists()
	if want == nil && gen > 0 && !slices.Contains(m.model.kept(), gen) {
		want = hakoniwa.ErrGenerationNotFound
	}
	m.wantExactly(err, want)
	if err != nil {
		return
	}
	if gen == hakoniwa.HeadGeneration {
		gen = m.model.head // as it was before the workspace is saved
	}
	if m.model.state == hakoniwa.StateReady && !discard {
		m.wantSaved(r.Saved, m.model.save(hakoniwa.KindPreRestore, "", gen))
	} else if r.Saved != nil {
		t.Fatalf("saved = %+v, want nothing", r.Saved)
	}
	m.model.start(gen)
}

func (m *machine) destroy(t *rapid.T) {
	retain := rapid.SampledFrom([]time.Duration{0, time.Hour, hakoniwa.MaxRetention}).Draw(t, "retain")
	earliest := m.now().Add(retain)
	err := m.Destroy(t.Context(), ns, id, retain)
	if m.model.state == "" {
		m.wantExactly(err, hakoniwa.ErrNotFound)
		return
	}
	must(m.t, err)
	switch {
	case retain == 0:
		m.model.reset()
	case m.model.state != hakoniwa.StateDestroyed: // repeating it changes nothing
		m.model.stop(hakoniwa.StateDestroyed, "", false)
		m.model.retainUntil = m.get().RetainUntil
		if until := m.model.retainUntil; until == nil || until.Before(earliest) || until.After(m.now().Add(retain)) {
			t.Fatalf("retained until %v, want %s from now", until, retain)
		}
	}
}

// invalid requests are refused in any state.
func (m *machine) invalid(t *rapid.T) {
	requests := map[string]func() error{
		"ensure": func() error {
			_, err := m.Ensure(t.Context(), ns, id, hakoniwa.EnsureRequest{IdleTimeoutSeconds: 1})
			return err
		},
		"exec": func() error {
			_, err := m.Exec(t.Context(), ns, id, hakoniwa.ExecRequest{})
			return err
		},
		"checkpoint": func() error {
			_, err := m.Checkpoint(t.Context(), ns, id, hakoniwa.CheckpointRequest{Label: strings.Repeat("x", 65)})
			return err
		},
		"restore": func() error {
			_, err := m.Restore(t.Context(), ns, id, hakoniwa.RestoreRequest{Gen: hakoniwa.HeadGeneration - 1})
			return err
		},
		"destroy": func() error { return m.Destroy(t.Context(), ns, id, -1) },
	}
	request := rapid.SampledFrom(slices.Sorted(maps.Keys(requests))).Draw(t, "request")
	m.wantExactly(requests[request](), hakoniwa.ErrInvalidArgument)
}

// pass lets time pass, which alone has no effect. Some of the durations are, or
// add up to, exactly a timeout.
func (m *machine) pass(t *rapid.T) {
	d := rapid.SampledFrom([]time.Duration{time.Minute, 15 * time.Minute, 29 * time.Minute, idleTimeout, time.Hour}).Draw(t, "duration")
	m.advance(d)
	m.model.now += d
}

func (m *machine) sweepAll(t *rapid.T) {
	if m.model.state == "" {
		m.Sweep(t.Context())
		return
	}
	m.sweep()
	m.model.sweep()
}

func (m *machine) collect(t *rapid.T) {
	expired := m.model.retainUntil != nil && !m.now().Before(*m.model.retainUntil)
	m.Collect(t.Context())
	if expired {
		m.model.reset()
	}
}

// lose takes the sandbox away, which a sweep or a new Manager notices.
func (m *machine) lose(t *rapid.T) {
	if m.model.state != hakoniwa.StateReady {
		return
	}
	m.loseSandbox()
	clean := !m.model.dirty
	if rapid.Bool().Draw(t, "restart") {
		m.restart()
		clean = false
	} else {
		m.sweep()
	}
	m.model.stop(hakoniwa.StateSuspended, hakoniwa.ReasonPodLost, clean)
}

// replace is a restart of the Manager, which then has to assume changes.
func (m *machine) replace(*rapid.T) {
	m.restart()
	m.model.dirty = m.model.state == hakoniwa.StateReady
	m.model.used = m.model.now
}

// check compares everything that can be seen without changing anything.
func (m *machine) check(t *rapid.T) {
	s, err := m.Get(t.Context(), ns, id)
	if m.model.state == "" {
		m.wantExactly(err, hakoniwa.ErrNotFound)
		_, err = m.ListGenerations(t.Context(), ns, id)
		m.wantExactly(err, hakoniwa.ErrNotFound)
		m.wantSandboxes(0)
		if n := m.objects(""); n != 0 {
			t.Fatalf("%d objects are left", n)
		}
		return
	}
	must(m.t, err)
	if s.State != m.model.state || s.HeadGen != m.model.head || s.Reason != m.model.reason || s.Incarnation != m.model.incarnation {
		t.Fatalf("session = %+v, want %s, head %d, reason %q, incarnation %s", s, m.model.state, m.model.head, m.model.reason, m.model.incarnation)
	}
	if suspended := s.State == hakoniwa.StateSuspended; (s.Clean != nil) != suspended || suspended && *s.Clean != m.model.clean {
		t.Fatalf("clean = %v in state %s, want %t if suspended, or else nil", s.Clean, s.State, m.model.clean)
	}
	if got, want := s.RetainUntil, m.model.retainUntil; (got != nil) != (want != nil) || got != nil && !got.Equal(*want) {
		t.Fatalf("retained until %v, want %v", got, want)
	}
	m.checkGenerations(t)
	if m.model.state != hakoniwa.StateReady {
		m.wantSandboxes(0)
		return
	}
	refs, err := m.runtime.ListSandboxes(t.Context())
	must(m.t, err)
	if len(refs) != 1 {
		t.Fatalf("there are %d sandboxes, want 1", len(refs))
	}
	if got := readFiles(m.t, m.runtime.Workspace(refs[0])); !maps.Equal(got, m.model.files.texts()) {
		t.Fatalf("workspace = %.200q, want %.200q", got, m.model.files.texts())
	}
}

// chunksOf returns the size of the chunks of a generation by path.
func (m *machine) chunksOf(gen int64) map[string]int64 {
	m.t.Helper()
	manifests, err := m.ListGenerations(m.t.Context(), ns, id)
	must(m.t, err)
	chunks := map[string]int64{}
	for _, g := range manifests {
		if g.Gen != gen {
			continue
		}
		for _, layer := range g.Layers {
			for _, chunk := range layer.Chunks {
				chunks[chunk.Path] = chunk.Bytes
			}
		}
	}
	return chunks
}

func (m *machine) checkGenerations(t *rapid.T) {
	manifests, err := m.ListGenerations(t.Context(), ns, id)
	must(m.t, err)
	got := make([]string, 0, len(manifests))
	for _, g := range slices.Backward(manifests) {
		label := ""
		if g.Label != nil {
			label = *g.Label
		}
		if (g.Label != nil) != (g.Kind == hakoniwa.KindManual) || g.Incarnation != m.model.incarnation {
			t.Fatalf("manifest = %+v, want a label if manual, and incarnation %s", g, m.model.incarnation)
		}
		got = append(got, fmt.Sprintf("%d %s %q after %d", g.Gen, g.Kind, label, g.ParentGen))
	}
	kept := m.model.kept()
	want := make([]string, 0, len(kept))
	for _, gen := range kept {
		g := m.model.gens[gen]
		want = append(want, fmt.Sprintf("%d %s %q after %d", gen, g.kind, g.label, g.parent))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("generations = %q, want %q", got, want)
	}
	// What is stored is exactly what the generations refer to.
	used := map[string]bool{}
	for _, g := range manifests {
		for _, layer := range g.Layers {
			for _, chunk := range layer.Chunks {
				used[chunk.Path] = true
			}
		}
	}
	for path := range used {
		if m.objects(path) != 1 {
			t.Fatalf("%s is missing", path)
		}
	}
	if n := m.chunks(); n != len(used) {
		t.Fatalf("%d chunks, want %d", n, len(used))
	}
}

func readFiles(t proptest.TB, dir string) map[string]string {
	entries, err := os.ReadDir(dir)
	must(t, err)
	found := map[string]string{}
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(dir, entry.Name())) //nolint:gosec // test files
		must(t, err)
		found[entry.Name()] = string(content)
	}
	return found
}

// checkSession runs random operations on one session and compares the Manager
// with the model after each of them. The weights say how often to do what.
func checkSession(t *rapid.T, limits hakoniwa.Limits, weights map[string]int) {
	newMachine(t, limits).repeat(t, weights)
}

func newMachine(t *rapid.T, limits hakoniwa.Limits) *machine {
	m := &machine{
		env:          newLimitedEnv(proptest.Wrap(t), limits),
		model:        model{limits: limits},
		incarnations: map[string]bool{},
	}
	m.runtime.ChunkBytes = 200
	m.model.chunks = m.chunksOf
	m.model.reset()
	return m
}

func (m *machine) repeat(t *rapid.T, weights map[string]int) {
	do := map[string]func(*rapid.T){
		"ensure":     m.ensure,
		"exec":       m.exec,
		"outside":    m.outside,
		"checkpoint": m.checkpoint,
		"restore":    m.restore,
		"destroy":    m.destroy,
		"invalid":    m.invalid,
		"pass":       m.pass,
		"sweep":      m.sweepAll,
		"collect":    m.collect,
		"lose":       m.lose,
		"replace":    m.replace,
	}
	actions := map[string]func(*rapid.T){"": m.check}
	for name, weight := range weights {
		for i := range weight {
			actions[fmt.Sprintf("%s %d", name, i+1)] = do[name]
		}
	}
	t.Repeat(actions)
}

// TestPropertySession has limits that are out of reach, so that histories get
// long.
func TestPropertySession(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		checkSession(t, hakoniwa.Limits{Generations: 10_000, SandboxLifetime: 10_000 * time.Hour}, map[string]int{
			"ensure": 5, "exec": 7, "outside": 2, "checkpoint": 4, "restore": 3, "destroy": 1, "invalid": 1,
			"pass": 1, "sweep": 1, "lose": 1, "replace": 1,
		})
	})
}

// TestPropertyEviction has room for few generations.
func TestPropertyEviction(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		limits := hakoniwa.Limits{
			Generations:     rapid.IntRange(1, 4).Draw(t, "generations"),
			SandboxLifetime: 10_000 * time.Hour,
		}
		checkSession(t, limits, map[string]int{
			"ensure": 3, "exec": 8, "checkpoint": 6, "restore": 4, "pass": 1, "sweep": 1, "replace": 1,
		})
	})
}

// TestPropertyEvictionByBytes has room for any generation, but not for many that
// share little. They start out with a layer to share. Going back to older ones
// makes the history branch.
func TestPropertyEvictionByBytes(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		limits := hakoniwa.Limits{
			Generations:     rapid.SampledFrom([]int{4, 10_000}).Draw(t, "generations"),
			GenerationBytes: rapid.Int64Range(3_000, 4_500).Draw(t, "bytes"),
			SandboxLifetime: 10_000 * time.Hour,
		}
		m := newMachine(t, limits)
		m.ensure(t)
		m.run(t, "write", "a", noise[0])
		m.run(t, "extend", "a", "")
		m.checkpoint(t)
		m.repeat(t, map[string]int{"exec": 8, "checkpoint": 8, "restore": 4, "sweep": 1, "replace": 1, "ensure": 1})
	})
}

// TestPropertyLifetime is about what happens as time passes. The lifetime is
// longer than the idle timeout, but not much.
func TestPropertyLifetime(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		checkSession(t, hakoniwa.Limits{Generations: 3, SandboxLifetime: 45 * time.Minute}, map[string]int{
			"ensure": 5, "exec": 3, "outside": 1, "checkpoint": 1, "restore": 1, "destroy": 2,
			"pass": 6, "sweep": 4, "collect": 3, "replace": 1,
		})
	})
}
