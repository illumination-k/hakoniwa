package hakoniwa

import "testing"

func TestHeadBase(t *testing.T) {
	tests := []struct {
		name     string
		base     HeadBase
		gens     []int64
		wantHead int64
		wantNext int64
	}{
		{"new session", HeadBase{}, nil, 0, 1},
		{"first checkpoint", HeadBase{}, []int64{1}, 1, 2},
		{"linear history", HeadBase{}, []int64{1, 2, 3, 4, 5, 6, 7}, 7, 8},
		{"order does not matter", HeadBase{}, []int64{3, 7, 1}, 7, 8},
		{"restored g3 of g1..g7", HeadBase{3, 7}, []int64{1, 2, 3, 4, 5, 6, 7}, 3, 8},
		{"checkpoint after restore", HeadBase{3, 7}, []int64{1, 2, 3, 4, 5, 6, 7, 8}, 8, 9},
		{"restored to empty", HeadBase{0, 7}, []int64{1, 2, 3, 4, 5, 6, 7}, 0, 8},
		{"restored to newest", HeadBase{7, 7}, []int64{6, 7}, 7, 8},
		{"deleted numbers are not reused", HeadBase{3, 7}, []int64{3}, 3, 8},
		{"old generations evicted", HeadBase{3, 7}, []int64{9, 10}, 10, 11},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.base.Head(tt.gens); got != tt.wantHead {
				t.Errorf("Head = %d, want %d", got, tt.wantHead)
			}
			if got := tt.base.NextGen(tt.gens); got != tt.wantNext {
				t.Errorf("NextGen = %d, want %d", got, tt.wantNext)
			}
		})
	}
}
