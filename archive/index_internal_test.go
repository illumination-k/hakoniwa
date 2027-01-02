package archive

import (
	"context"
	"testing"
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
