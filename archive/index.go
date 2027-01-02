package archive

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// Index tells in which layer each entry of a workspace is, and what the entry
// looked like to the file system at the time. By that [CreateLayer] finds what
// changed without reading any content. It is only valid for the directory it was
// made from, and is not meant to be stored. It is never modified.
type Index struct {
	entries map[string]*entry // by path relative to the workspace
	layers  []layerInfo       // oldest first
}

// layerInfo describes a layer as it was written.
type layerInfo struct {
	cost int64
	// deleted are paths hidden in all layers below, with everything in them, and
	// the oldest layer that has each.
	deleted map[string]int
}

type entry struct {
	signature
	// first is, for a regular file, the entry of its layer that has the content.
	// It is another one if this entry is a hard link.
	first string
	layer int
	// oldest is the oldest layer with anything at this path that no layer deletes.
	// Deleting the path concerns only the layers from there on.
	oldest int
}

// signature is how the file system describes an entry. The change time cannot be
// set by programs, so it reveals changes even if they restore the other times.
type signature struct {
	mode     uint32
	size     int64
	modified unix.Timespec
	changed  unix.Timespec
	inode    inode
	links    uint64
}

type inode struct{ dev, ino uint64 }

func (s signature) kind() uint32  { return s.mode & unix.S_IFMT }
func (s signature) isDir() bool   { return s.kind() == unix.S_IFDIR }
func (s signature) isFile() bool  { return s.kind() == unix.S_IFREG }
func (s signature) perm() int64   { return int64(s.mode & 0o777) }
func (s signature) hasLink() bool { return s.isFile() && s.links > 1 }

// same tells whether nothing that an archive keeps can have changed. The times of
// directories are not kept, and change with every file created in them.
func (s signature) same(other signature) bool {
	if s.isDir() {
		return s.mode == other.mode
	}
	return s == other
}

// statWith calls a stat function until it is not interrupted by a signal, as it
// can be on FUSE.
func statWith(stat func(*unix.Stat_t) error) (signature, error) {
	var s unix.Stat_t
	for {
		err := stat(&s)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		// The types of some fields depend on the system.
		return signature{
			mode:     uint32(s.Mode),
			size:     s.Size,
			modified: s.Mtim,
			changed:  s.Ctim,
			inode:    inode{dev: uint64(s.Dev), ino: s.Ino}, //nolint:gosec // only compared
			links:    uint64(s.Nlink),
		}, err
	}
}

func lstat(name string) (signature, error) {
	s, err := statWith(func(s *unix.Stat_t) error { return unix.Lstat(name, s) })
	if err != nil {
		return s, &fs.PathError{Op: "lstat", Path: name, Err: err}
	}
	return s, nil
}

// entryCost is what an entry counts for in addition to its content.
const entryCost = 1 << 10

// cost estimates what the entry at rel occupies in a layer.
func (e *entry) cost(rel string) int64 {
	if e.isFile() && e.first == rel {
		return entryCost + e.size
	}
	return entryCost
}

// tree is a workspace as found on disk.
type tree struct {
	entries map[string]*entry
	order   []string // parents first
	files   int64    // entries other than directories
	// links are the files with several names in the tree, in order.
	links map[inode][]string
	// scanned is when the scan ended.
	scanned time.Time
}

func newTree() *tree {
	return &tree{entries: map[string]*entry{}, links: map[inode][]string{}}
}

// add returns nil if entries of that kind are not archived.
func (t *tree) add(rel string, s signature) *entry {
	e := &entry{signature: s}
	switch s.kind() {
	case unix.S_IFDIR:
	case unix.S_IFLNK:
		t.files++
	case unix.S_IFREG:
		t.files++
		e.first = rel
		if s.hasLink() {
			t.links[s.inode] = append(t.links[s.inode], rel)
			e.first = t.links[s.inode][0]
		}
	default:
		return nil
	}
	t.entries[rel] = e
	t.order = append(t.order, rel)
	return e
}

// scan describes what an archive of dir would have. It enforces the limits as
// far as possible without creating one.
func scan(ctx context.Context, dir string, opts Options) (*tree, error) {
	if err := finishWriteback(dir); err != nil {
		return nil, err
	}
	t := newTree()
	var content int64
	// WalkDir visits each directory in lexical order, parents first, and does
	// not follow symlinks.
	err := filepath.WalkDir(dir, func(name string, found fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if excluded(opts.Patterns, rel) {
			if found.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		s, err := lstat(name)
		if err != nil {
			return err
		}
		e := t.add(rel, s)
		if e == nil {
			return nil
		}
		limit := func(kind LimitKind, limit, actual int64) error {
			return &LimitError{Kind: kind, Limit: limit, Actual: actual, Entry: opts.Root + "/" + rel}
		}
		if count := int64(len(t.order)); count > opts.MaxFiles {
			return limit(LimitFiles, opts.MaxFiles, count)
		}
		if e.first != rel {
			return nil
		}
		if s.size > opts.MaxSingleFile {
			return limit(LimitSingleFile, opts.MaxSingleFile, s.size)
		}
		if content += s.size; content > opts.MaxBytes {
			return limit(LimitBytes, opts.MaxBytes, content)
		}
		return nil
	})
	t.scanned = time.Now()
	return t, err
}

// settle waits until the clock that files get their times from has advanced since
// the scan. Otherwise a file could be changed after it and still look the same.
func (t *tree) settle(ctx context.Context) error {
	const tick = 20 * time.Millisecond // at least twice that of common kernels
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(tick - time.Since(t.scanned)):
		return nil
	}
}

// pending is the layer of entries that no existing layer has.
const pending = -1

// compare assigns the entries that are as in base to their layers, and the others
// to pending. It returns the paths that are gone, without what was in them, and the
// oldest layer that has each.
func (t *tree) compare(base *Index) (changed bool, deleted map[string]int) {
	for _, rel := range t.order {
		e := t.entries[rel]
		e.layer, e.oldest = pending, len(base.layers)
		if old, ok := base.entries[rel]; ok {
			e.oldest = old.oldest
			if e.same(old.signature) {
				e.layer, e.first = old.layer, old.first
			}
		}
	}
	// A hard link needs the entry with the content in its own layer. So all names
	// of a file are in the same layer, even if only one is new.
	for _, rel := range t.order {
		e := t.entries[rel]
		if !e.isFile() {
			continue
		}
		names := []string{rel}
		if e.hasLink() {
			names = t.links[e.inode]
		}
		if names[0] == rel && !t.stored(names) {
			for _, name := range names {
				t.entries[name].layer, t.entries[name].first = pending, rel
			}
		}
	}
	for _, e := range t.entries {
		changed = changed || e.layer == pending
	}
	deleted = map[string]int{}
	for rel, old := range base.entries {
		// What replaces a directory does not hide what was in it.
		if e, ok := t.entries[rel]; ok && (e.isDir() || !old.isDir()) {
			continue
		}
		parent := path.Dir(rel)
		if e, ok := t.entries[parent]; parent == "." || ok && e.isDir() {
			deleted[rel] = old.oldest
		}
	}
	return changed || len(deleted) > 0, deleted
}

// stored tells whether an existing layer has all names of a file, including the
// one with the content. That may be gone without any trace at the others, as when
// its directory was moved to where it is left out.
func (t *tree) stored(names []string) bool {
	first := t.entries[names[0]].first
	return slices.Contains(names, first) && !slices.ContainsFunc(names, func(name string) bool {
		e := t.entries[name]
		return e.layer == pending || e.first != first
	})
}

// assign puts all entries that are pending or in a layer from number on into that
// layer, along with their parent directories, as every layer has those.
func (t *tree) assign(number int) (cost int64) {
	for _, rel := range t.order {
		if e := t.entries[rel]; e.layer != pending && e.layer < number {
			continue
		}
		for name := rel; name != "."; name = path.Dir(name) {
			t.entries[name].layer = number
		}
	}
	for rel, e := range t.entries {
		if e.layer == number {
			e.oldest = min(e.oldest, number)
			cost += e.cost(rel)
		}
	}
	return cost
}

// minMerge is the cost up to which layers are merged in any case.
const minMerge = 1 << 20

// layersToKeep decides which layers a new one leaves as they are: that many of
// the oldest. The new one replaces the others. So layers become smaller by at
// least half from each to the next, which bounds their number as well as how often
// the same content is written again.
//
// It gets the cost of what changed and, for each layer, the cost of what is still
// in use and of all it was written with.
func layersToKeep(changed int64, live, written []int64) int {
	keep, above := len(live), changed
	for i, cost := range slices.Backward(live) {
		if cost <= 2*max(above, minMerge) || cost < written[i]/2 {
			keep = i
		}
		above += cost
	}
	return keep
}

// costs are the arguments for layersToKeep.
func (t *tree) costs(base *Index) (changed int64, live, written []int64) {
	live = make([]int64, len(base.layers))
	for rel, e := range t.entries {
		if e.layer == pending {
			changed += e.cost(rel)
		} else {
			live[e.layer] += e.cost(rel)
		}
	}
	for _, layer := range base.layers {
		written = append(written, layer.cost)
	}
	return changed, live, written
}

// plan decides which layers of base to keep and assigns all entries to those or to
// the new layer on top of them. It returns base itself if nothing changed. Without a
// base everything is new.
func (t *tree) plan(base *Index, merge mergePolicy) (keep int, next *Index) {
	full := base == nil
	if full {
		base = &Index{}
	}
	changed, deleted := t.compare(base)
	if !changed && !full {
		return len(base.layers), base
	}
	keep = merge(t.costs(base))
	for _, layer := range base.layers[keep:] {
		for rel, oldest := range layer.deleted {
			if other, ok := deleted[rel]; ok {
				oldest = min(oldest, other)
			}
			deleted[rel] = oldest
		}
	}
	// Otherwise paths that came and went would add up until the next full layer.
	maps.DeleteFunc(deleted, func(_ string, oldest int) bool { return oldest >= keep })
	size := 0
	for rel := range deleted {
		size += len(rel) + 1
	}
	if size > maxDeleted {
		keep, deleted = 0, nil // there is nothing below to delete from
	}
	info := layerInfo{cost: t.assign(keep), deleted: deleted}
	return keep, &Index{entries: t.entries, layers: append(slices.Clone(base.layers[:keep]), info)}
}
