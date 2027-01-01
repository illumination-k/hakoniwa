package hakoniwa

// HeadBase anchors the head across restores. Gen is the generation restored
// to (0 is the empty workspace) and MaxGen is the highest generation that
// existed at that moment, so anything above MaxGen was committed afterwards.
type HeadBase struct {
	Gen    int64 `json:"gen"`
	MaxGen int64 `json:"max_gen"`
}

// Head returns the current generation given the committed generations, in any
// order. 0 means the empty workspace.
func (b HeadBase) Head(gens []int64) int64 {
	if newest := maxGen(gens); newest > b.MaxGen {
		return newest
	}
	return b.Gen
}

// NextGen returns the number for the next checkpoint. Numbers up to MaxGen are
// never reused, even when those generations have been deleted since.
func (b HeadBase) NextGen(gens []int64) int64 {
	return max(maxGen(gens), b.MaxGen) + 1
}

func maxGen(gens []int64) int64 {
	var newest int64
	for _, g := range gens {
		newest = max(newest, g)
	}
	return newest
}
