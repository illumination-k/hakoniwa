package archive_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/illumination-k/hakoniwa/archive"
)

// Writing files to the disk is not a change, whenever the kernel does it. Only
// Btrfs puts this to the test, so it takes a temporary directory there.
func TestWritebackIsNoChange(t *testing.T) {
	for range 10 {
		checkWriteback(t)
	}
}

func checkWriteback(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	names := make([]string, 50)
	for i := range names {
		name := fmt.Sprint("file", i)
		write(t, dir, name, strings.Repeat(fmt.Sprintln(i), 1+i*500))
		names[i] = filepath.Join(dir, name)
	}
	layer, err := archive.CreateLayer(t.Context(), dir, t.TempDir(), nil, archive.Options{})
	must(t, err)
	for _, name := range names {
		file, openErr := os.Open(name) //nolint:gosec // a test file
		must(t, openErr)
		must(t, file.Sync())
		must(t, file.Close())
	}
	again, err := archive.CreateLayer(t.Context(), dir, t.TempDir(), layer.Index, archive.Options{})
	must(t, err)
	if again.File != nil {
		t.Fatal("unchanged files count as changed")
	}
}
