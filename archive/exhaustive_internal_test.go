package archive

import (
	"archive/tar"
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// node is an entry of a model workspace.
type node struct {
	rel string
	// file tells files apart, by inode as well as by content. Those with the same
	// one are hard links. It is 0 for a directory.
	file int
}

// workspaces are all with these paths, in the order of a scan: nested ones, each
// missing, a file or (but for the last) a directory, and b, missing or a file.
func workspaces(nested []string, files int) [][]node {
	var below func(rels []string) [][]node
	below = func(rels []string) [][]node {
		all := [][]node{nil}
		for file := 1; file <= files; file++ {
			all = append(all, []node{{rels[0], file}})
		}
		if len(rels) > 1 {
			for _, children := range below(rels[1:]) {
				all = append(all, append([]node{{rels[0], 0}}, children...))
			}
		}
		return all
	}
	as, bs := below(nested), below([]string{"b"})
	all := make([][]node, 0, len(as)*len(bs))
	for _, a := range as {
		for _, b := range bs {
			all = append(all, slices.Concat(a, b))
		}
	}
	return all
}

// scanned is what scan would find. Without exact counts, the number of links of a
// file does not reveal that one was added or removed, as when its directory was
// moved to or from where it is left out.
func scanned(nodes []node, exact bool) *tree {
	links := map[int]uint64{}
	for _, n := range nodes {
		links[n.file]++
	}
	t := newTree()
	for _, n := range nodes {
		s := signature{mode: unix.S_IFDIR}
		if n.file != 0 {
			s = signature{mode: unix.S_IFREG, inode: inode{ino: uint64(n.file)}, links: 2} //nolint:gosec // small
			if exact {
				s.links = links[n.file]
			}
		}
		t.add(n.rel, s)
	}
	return t
}

// modelLayer is a layer as it is stored. The size of a file stands for its content.
type modelLayer struct {
	headers []tar.Header
	deleted []string
}

func stored(t *tree, next *Index, number int) modelLayer {
	layer := modelLayer{deleted: slices.Sorted(maps.Keys(next.layers[number].deleted))}
	for _, rel := range t.order {
		e := t.entries[rel]
		if e.layer != number {
			continue
		}
		header := tar.Header{Name: Root + "/" + rel, Typeflag: tar.TypeDir}
		switch {
		case e.isDir():
		case e.first == rel:
			header.Typeflag = tar.TypeReg
			header.Size = int64(e.inode.ino) //nolint:gosec // small
		default:
			header.Typeflag = tar.TypeLink
			header.Linkname = Root + "/" + e.first
		}
		layer.headers = append(layer.headers, header)
	}
	return layer
}

// extracted is what the layers give, other than the files on disk.
func extracted(layers []modelLayer) ([]node, *extractor, error) {
	x := newExtractor(nil, Options{}.withDefaults(), len(layers))
	type origin struct {
		layer int
		name  string
	}
	files := map[string]origin{} // where each path has its content from
	sizes := map[origin]int{}
	var nodes []node
	for number, layer := range slices.Backward(layers) {
		l := x.newLayer(number)
		if len(layer.deleted) > 0 {
			l.layers[number].deleted = map[string]int{}
			for _, rel := range layer.deleted {
				l.layers[number].deleted[rel] = number
			}
		}
		for _, header := range layer.headers {
			rel, create, err := l.admit(&header)
			if err != nil {
				return nil, nil, err
			}
			if !create {
				continue
			}
			nodes = append(nodes, node{rel: rel})
			switch header.Typeflag {
			case tar.TypeReg:
				files[rel] = origin{number, header.Name}
				sizes[files[rel]] = int(header.Size)
			case tar.TypeLink:
				files[rel] = origin{number, header.Linkname}
			}
		}
		l.hideDeleted()
	}
	slices.SortFunc(nodes, func(a, b node) int { return cmp.Compare(a.rel, b.rel) })
	inodes := map[int]origin{}
	for i, n := range nodes {
		from, ok := files[n.rel]
		if !ok {
			continue
		}
		file := sizes[from]
		if other, ok := inodes[file]; ok && other != from {
			return nil, nil, fmt.Errorf("%s is no longer a hard link", n.rel)
		}
		inodes[file] = from
		nodes[i].file = file
	}
	return nodes, x, nil
}

// state is a saved workspace. All that the next layer depends on is in it.
type state struct {
	nodes  []node
	index  *Index
	layers []modelLayer
	from   *state
}

func (s *state) key() string {
	var b []byte
	text := func(s string) { b = append(append(b, s...), ';') }
	number := func(n int) { b = append(strconv.AppendInt(b, int64(n), 10), ';') }
	for _, n := range s.nodes {
		e := s.index.entries[n.rel]
		text(n.rel)
		number(n.file)
		text(e.first)
		number(e.layer)
		number(e.oldest)
	}
	for i, layer := range s.layers {
		text("|")
		for _, header := range layer.headers {
			text(header.Name)
			number(int(header.Typeflag))
			number(int(header.Size))
			text(header.Linkname)
		}
		for _, rel := range layer.deleted {
			text(rel)
			number(s.index.layers[i].deleted[rel])
		}
	}
	return string(b)
}

func (s *state) String() string {
	if s == nil {
		return ""
	}
	return fmt.Sprintf("%v%v, stored as %+v\n", s.from, s.nodes, s.layers)
}

// check returns the index after restoring s, which must give the same workspace.
func (s *state) check(exact bool) (*Index, error) {
	nodes, x, err := extracted(s.layers)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(nodes, s.nodes) {
		return nil, fmt.Errorf("restored %v", nodes)
	}
	index, err := x.index(scanned(nodes, exact))
	if err != nil {
		return nil, err
	}
	for rel, e := range s.index.entries {
		if got := index.entries[rel]; got.layer != e.layer || got.first != e.first {
			return nil, fmt.Errorf("the index has %s in layer %d as %q, after restoring in %d as %q", rel, e.layer, e.first, got.layer, got.first)
		}
	}
	for number, layer := range s.layers {
		for _, rel := range layer.deleted {
			if !slices.ContainsFunc(s.layers[:number], func(older modelLayer) bool {
				return slices.ContainsFunc(older.headers, func(h tar.Header) bool { return h.Name == Root+"/"+rel })
			}) {
				return nil, fmt.Errorf("layer %d deletes %s, which no older one has", number, rel)
			}
		}
	}
	return index, nil
}

// Every state that can be reached is checked, so this holds after any number of
// generations and restores, and whichever layers are merged, as long as there are
// no more paths, files and layers than here.
func TestExhaustiveLayers(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		nested        []string
		files, layers int
		exact         bool
	}{
		{[]string{"a", "a/x", "a/x/y"}, 2, 2, false},
		{[]string{"a", "a/x", "a/x/y"}, 2, 2, true},
		{[]string{"a", "a/x"}, 1, 3, false},
	} {
		t.Run(fmt.Sprintf("depth=%d,files=%d,layers=%d,exact=%t", len(test.nested), test.files, test.layers, test.exact), func(t *testing.T) {
			t.Parallel()
			all := workspaces(test.nested, test.files)
			seen := map[string]bool{}
			var queue []*state
			visit := func(s *state) {
				if key := s.key(); !seen[key] {
					seen[key] = true
					queue = append(queue, s)
				}
			}
			save := func(from *state, nodes []node, keep int) {
				found := scanned(nodes, test.exact)
				var base *Index
				var layers []modelLayer
				if from != nil {
					base, layers = from.index, from.layers
				}
				_, next := found.plan(base, func(int64, []int64, []int64) int { return keep })
				if next == base {
					if !slices.Equal(nodes, from.nodes) {
						t.Fatalf("%v%v counts as unchanged", from, nodes)
					}
					return
				}
				layers = append(slices.Clone(layers[:keep]), stored(found, next, keep))
				visit(&state{nodes, next, layers, from})
			}
			for _, nodes := range all {
				save(nil, nodes, 0)
			}
			for len(queue) > 0 {
				s := queue[0]
				queue = queue[1:]
				restored, err := s.check(test.exact)
				if err != nil {
					t.Fatalf("%v%v", s, err)
				}
				visit(&state{s.nodes, restored, s.layers, s})
				for _, nodes := range all {
					for keep := range min(len(s.layers), test.layers-1) + 1 {
						save(s, nodes, keep)
					}
				}
			}
			t.Logf("%d states", len(seen))
		})
	}
}
