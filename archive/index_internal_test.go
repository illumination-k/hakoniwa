package archive

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// CreateLayerKeeping is CreateLayer with the number of layers to keep decided by
// the test, as small workspaces would always be merged into one layer.
func CreateLayerKeeping(ctx context.Context, dir, tempDir string, base *Index, opts Options, keep int) (*Layer, error) {
	return createSettledLayer(ctx, dir, tempDir, base, opts, func(_ int64, live, _ []int64) int { return min(keep, len(live)) })
}

func TestLayersToKeep(t *testing.T) {
	const mib = 1 << 20
	for name, test := range map[string]struct {
		changed       int64
		live, written []int64
		want          int
	}{
		"no layers":                         {1, nil, nil, 0},
		"small change":                      {1, []int64{100 * mib}, []int64{100 * mib}, 1},
		"small workspace":                   {1, []int64{2 * mib}, []int64{2 * mib}, 0},
		"just above":                        {1, []int64{2*mib + 1}, []int64{2*mib + 1}, 1},
		"large change":                      {50 * mib, []int64{100 * mib}, []int64{100 * mib}, 0},
		"mostly garbage":                    {1, []int64{49 * mib}, []int64{100 * mib}, 0},
		"only the small layer on top":       {1, []int64{100 * mib, 10 * mib, mib}, []int64{100 * mib, 10 * mib, mib}, 2},
		"layers above add up":               {mib, []int64{100 * mib, 7 * mib, 3 * mib}, []int64{100 * mib, 7 * mib, 3 * mib}, 1},
		"garbage below takes all above too": {1, []int64{100 * mib, 20 * mib, 9 * mib}, []int64{100 * mib, 50 * mib, 9 * mib}, 1},
	} {
		if got := layersToKeep(test.changed, test.live, test.written); got != test.want {
			t.Errorf("%s: keep = %d, want %d", name, got, test.want)
		}
	}
}

// Layers must stay few, and content must not be written again too often.
func TestLayersToKeepInTheLongRun(t *testing.T) {
	const mib, turns = 1 << 20, 1000
	layers := []int64{16 << 30}
	var written int64
	for range turns {
		keep := layersToKeep(10*mib, layers, layers)
		merged := int64(10 * mib)
		for _, cost := range layers[keep:] {
			merged += cost
		}
		layers = append(layers[:keep:keep], merged)
		written += merged
		if len(layers) > 12 {
			t.Fatalf("%d layers", len(layers))
		}
	}
	// A full archive each time would be more than 16 GiB per turn.
	if average := written / turns; average > 200*mib {
		t.Errorf("%d MiB written per turn on average", average/mib)
	}
}

// The index would describe the file as it was before the change, and the next
// layer would lack it.
func TestChangeAfterScanFails(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "file")
	if err := os.WriteFile(name, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{}.withDefaults()
	found, err := scan(t.Context(), dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := found.settle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("behind"), 0o600); err != nil { // of the same size
		t.Fatal(err)
	}
	if _, err := found.write(t.Context(), dir, t.TempDir(), 0, nil, opts); err == nil {
		t.Error("the changed file was archived")
	}
}

// A list of deleted paths that Extract would refuse must not be written.
func TestTooManyDeletionsGiveFullLayer(t *testing.T) {
	dir := t.TempDir()
	save := func(base *Index) *Layer {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		layer, err := CreateLayerKeeping(t.Context(), dir, t.TempDir(), base, Options{}, 1)
		if err != nil {
			t.Fatal(err)
		}
		return layer
	}
	first := save(nil)
	for _, test := range []struct{ size, keep int }{{maxDeleted, 1}, {maxDeleted + 1, 0}} {
		// Two paths, each with a NUL byte after it.
		deleted := map[string]int{strings.Repeat("a", test.size/2): 0, strings.Repeat("b", test.size-test.size/2-2): 0}
		base := &Index{entries: first.Index.entries, layers: []layerInfo{first.Index.layers[0], {deleted: deleted}}}
		if layer := save(base); layer.Keep != test.keep {
			t.Errorf("%d bytes: Keep = %d, want %d", test.size, layer.Keep, test.keep)
		}
	}
}

// Merging has to forget no deletion, except of what is in none of the layers below.
func TestMergeDeletions(t *testing.T) {
	base := &Index{entries: map[string]*entry{"b": {}, "new": {oldest: 2}}, layers: []layerInfo{{}, {deleted: map[string]int{"c": 0, "b": 1}}, {deleted: map[string]int{"a": 0, "b": 1, "d": 1}}}}
	for keep, want := range []map[string]int{{}, {"a": 0, "b": 0, "c": 0}, {"a": 0, "b": 0, "d": 1}, {"b": 0, "new": 2}} {
		_, next := newTree().plan(base, func(int64, []int64, []int64) int { return keep })
		if got := next.layers[keep].deleted; !maps.Equal(got, want) {
			t.Errorf("keep %d: deleted = %v, want %v", keep, got, want)
		}
	}
}

func TestContextReaderStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := contextReader{ctx, strings.NewReader("content")}
	if n, err := r.Read(make([]byte, 1)); n != 1 || err != nil {
		t.Errorf("Read = %d, %v", n, err)
	}
	cancel()
	if n, err := r.Read(make([]byte, 1)); n != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("Read after cancel = %d, %v", n, err)
	}
}

func TestSettleIsCancelable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// As if the scan ended in the future, so that only ctx can end it.
	if err := (&tree{scanned: time.Now().Add(time.Minute)}).settle(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// Merging is decided by these costs. They must be the same after a restore.
func TestCosts(t *testing.T) {
	dir := t.TempDir()
	var index *Index
	var files []string
	save := func(want []int64) {
		t.Helper()
		layer, err := CreateLayerKeeping(t.Context(), dir, t.TempDir(), index, Options{}, 9)
		if err != nil {
			t.Fatal(err)
		}
		index = layer.Index
		files = append(files, layer.File.Path)
		if got := index.written(); !slices.Equal(got, want) {
			t.Errorf("written = %d, want %d", got, want)
		}
	}
	write := func(name string, size int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	write("d/a", 1000)
	write("d/b", 200)
	write("c", 30)
	if err := errors.Join(os.Link(filepath.Join(dir, "c"), filepath.Join(dir, "link")), os.Symlink("c", filepath.Join(dir, "symlink"))); err != nil {
		t.Fatal(err)
	}
	save([]int64{6*entryCost + 1230}) // the content of c counts once
	write("d/a", 4)
	save([]int64{6*entryCost + 1230, 2*entryCost + 4}) // d is in every layer

	check := func(dir string, index *Index, edited int64) {
		t.Helper()
		found, err := scan(t.Context(), dir, Options{}.withDefaults())
		if err != nil {
			t.Fatal(err)
		}
		found.compare(index)
		changed, live, written := found.costs(index)
		if want := []int64{4*entryCost + 230, 2*entryCost + 4}; changed != edited || !slices.Equal(live, want) {
			t.Errorf("changed = %d, live = %d, want %d and %d", changed, live, edited, want)
		}
		if want := []int64{6*entryCost + 1230, 2*entryCost + 4}; !slices.Equal(written, want) {
			t.Errorf("written = %d, want %d", written, want)
		}
	}
	check(dir, index, 0)
	write("new1", 5)
	write("new2", 6)
	check(dir, index, 2*entryCost+11)

	layers := make([]io.Reader, 0, len(files))
	for _, name := range files {
		file, err := os.Open(name) //nolint:gosec // test files
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		layers = append(layers, file)
	}
	restored := t.TempDir()
	index, err := ExtractLayers(t.Context(), layers, restored, Options{})
	if err != nil {
		t.Fatal(err)
	}
	check(restored, index, 0)
}

func (i *Index) written() []int64 {
	costs := make([]int64, 0, len(i.layers))
	for _, layer := range i.layers {
		costs = append(costs, layer.cost)
	}
	return costs
}
