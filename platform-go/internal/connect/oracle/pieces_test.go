package oracle

import (
	"fmt"
	"math"
	"testing"
)

func TestCutLeavesNothingOut(t *testing.T) {
	f := func(seq, first, next, bytes uint64) file {
		return file{seq: seq, first: first, next: next, bytes: bytes}
	}
	for name, one := range map[string]struct {
		files    []file
		from, to uint64
		want     string
	}{
		"one file":                {[]file{f(1, 10, 20, pieceBytes*3)}, 12, 15, "[1]12-15 "},
		"small files go together": {[]file{f(1, 10, 20, 5), f(2, 20, 30, 5), f(3, 30, math.MaxUint64, 5)}, 12, 35, "[1 2 3]12-35 "},
		"large ones do not":       {[]file{f(1, 10, 20, pieceBytes), f(2, 20, 30, pieceBytes), f(3, 30, math.MaxUint64, 5)}, 10, 35, "[1]10-19 [2]20-29 [3]30-35 "},
		"the end is in the last":  {[]file{f(1, 10, 20, pieceBytes), f(2, 20, 30, pieceBytes)}, 19, 20, "[1]19-19 [2]20-20 "},
	} {
		got := ""
		for _, p := range cut(one.files, one.from, one.to) {
			var seqs []uint64
			for _, f := range p.files {
				seqs = append(seqs, f.seq)
			}
			got += fmt.Sprintf("%v%d-%d ", seqs, p.from, p.to)
		}
		if got != one.want {
			t.Errorf("%s: %s, not %s", name, got, one.want)
		}
	}
}

func TestSliceLeavesNothingOut(t *testing.T) {
	files := []file{{seq: 1, first: 10, next: 40}, {seq: 2, first: 40, next: math.MaxUint64}}
	for _, one := range [][2]uint64{{10, 10}, {12, 13}, {10, 100}, {38, 41}, {39, 1000}, {15, 10_000_019}} {
		next := one[0]
		for _, p := range slice(files, one[0], one[1]) {
			if p.from != next || p.to < p.from || len(p.files) == 0 || p.files[0].first > p.from || p.files[len(p.files)-1].next <= p.to {
				t.Errorf("%v: %+v does not go on from %d", one, p, next)
			}
			next = p.to + 1
		}
		if next != one[1]+1 {
			t.Errorf("%v ends at %d", one, next-1)
		}
	}
}
