package archive_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/illumination-k/hakoniwa/archive"
)

// Benchmark trees: deterministic content (a repeating byte pattern), so runs
// are comparable. Sizes are uncompressed totals.
var benchTrees = []struct {
	name  string
	files int
	size  int // bytes per file
}{
	{"Small_100x1KiB", 100, 1 << 10},
	{"Many_1000x1KiB", 1000, 1 << 10},
	{"Large_10x1MiB", 10, 1 << 20},
	{"Single_10MiB", 1, 10 << 20},
}

func writeBenchTree(b *testing.B, files, size int) string {
	b.Helper()
	dir := b.TempDir()
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i % 251)
	}
	for i := range files {
		sub := filepath.Join(dir, fmt.Sprintf("d%02d", i%10))
		if err := os.MkdirAll(sub, 0o750); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%04d.txt", i)), content, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	return dir
}

func BenchmarkCreate(b *testing.B) {
	for _, tree := range benchTrees {
		b.Run(tree.name, func(b *testing.B) {
			dir := writeBenchTree(b, tree.files, tree.size)
			tmp := b.TempDir()
			total := int64(tree.files * tree.size)
			b.SetBytes(total)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				f, err := archive.Create(context.Background(), dir, tmp, archive.Options{})
				if err != nil {
					b.Fatal(err)
				}
				_ = os.Remove(f.Path)
			}
		})
	}
}

func BenchmarkExtract(b *testing.B) {
	for _, tree := range benchTrees {
		b.Run(tree.name, func(b *testing.B) {
			dir := writeBenchTree(b, tree.files, tree.size)
			tmp := b.TempDir()
			f, err := archive.Create(context.Background(), dir, tmp, archive.Options{})
			if err != nil {
				b.Fatal(err)
			}
			blob, err := os.ReadFile(f.Path)
			if err != nil {
				b.Fatal(err)
			}
			total := int64(tree.files * tree.size)
			b.SetBytes(total)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out := filepath.Join(tmp, fmt.Sprintf("out%d", i))
				if err := os.MkdirAll(out, 0o750); err != nil {
					b.Fatal(err)
				}
				if err := archive.Extract(context.Background(), bytes.NewReader(blob), out, archive.Options{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
