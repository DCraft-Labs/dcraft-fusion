package files

import (
	"encoding/binary"
	"errors"
	"math/bits"
	"slices"

	"github.com/cespare/xxhash/v2"
)

// Limits of what is saved. Up to exactFiles every file has its own entry. Above that, files are
// put into groups and each group has one entry, so the state stays below 400 KB.
const (
	exactFiles = 1 << 14
	groupBits  = 14
	goneFiles  = 1 << 12
)

// seen is what is known about a file that was read.
type seen struct {
	ver  uint64 // 0: it must be read again
	rows int64  // how many rows of it were sent, at most
	pass uint32 // the last complete listing in which it was
	gone bool   // it is not in the bucket any more
}

// index knows which version of every file was read. While the source runs it is exact. Late
// files are found because every listing is compared with it: times are never used for that.
type index struct {
	files map[uint64]seen
	old   *indexState // saved groups that were not yet compared with the bucket
}

type indexState struct {
	Files  []byte `json:"files,omitempty"`  // id, version, rows
	Groups []byte `json:"groups,omitempty"` // count, fingerprint, most rows; one per group
	Gone   []byte `json:"gone,omitempty"`   // like Files
}

func idOf(name string) uint64 { return xxhash.Sum64String(name) }

func versionOf(o object) uint64 {
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], uint64(o.Size))
	h := xxhash.New()
	_, _ = h.WriteString(o.Version)
	_, _ = h.Write(size[:])
	return max(h.Sum64(), 1)
}

// fingerprint is the part of a file in the fingerprint of its group.
func fingerprint(id, ver uint64) uint64 {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[:8], id)
	binary.LittleEndian.PutUint64(b[8:], ver)
	return xxhash.Sum64(b[:])
}

type group struct {
	count uint64
	print uint64 // the sum over its files, so that single files can be taken out again
	rows  int64
}

func (x *index) save() *indexState {
	if x.old != nil {
		return x.old
	}
	out := &indexState{}
	if len(x.files) <= exactFiles {
		for id, f := range x.files {
			out.Files = appendFile(out.Files, id, f)
		}
		return out
	}
	groups := make([]group, 1<<groupBits)
	gone := 0
	for id, f := range x.files {
		if f.gone {
			if gone++; gone <= goneFiles {
				out.Gone = appendFile(out.Gone, id, f)
			}
			continue
		}
		g := &groups[id>>(64-groupBits)]
		g.count++
		g.print += fingerprint(id, f.ver)
		g.rows = max(g.rows, f.rows)
	}
	for _, g := range groups {
		out.Groups = binary.AppendUvarint(out.Groups, g.count)
		if g.count > 0 {
			out.Groups = binary.LittleEndian.AppendUint64(out.Groups, g.print)
			out.Groups = binary.AppendUvarint(out.Groups, uint64(g.rows))
		}
	}
	return out
}

func appendFile(b []byte, id uint64, f seen) []byte {
	b = binary.LittleEndian.AppendUint64(b, id)
	b = binary.LittleEndian.AppendUint64(b, f.ver)
	return binary.AppendUvarint(b, uint64(f.rows))
}

var errIndex = errors.New("the saved list of files cannot be read")

func loadIndex(s *indexState) (*index, error) {
	x := &index{files: map[uint64]seen{}}
	if s == nil {
		return x, nil
	}
	if err := x.take(s.Files, false); err != nil {
		return nil, err
	}
	if err := x.take(s.Gone, true); err != nil {
		return nil, err
	}
	if len(s.Groups) > 0 {
		x.old = s
	}
	return x, nil
}

func (x *index) take(b []byte, gone bool) error {
	for len(b) > 0 {
		if len(b) < 17 {
			return errIndex
		}
		id, ver := binary.LittleEndian.Uint64(b), binary.LittleEndian.Uint64(b[8:])
		rows, n := binary.Uvarint(b[16:])
		if n <= 0 {
			return errIndex
		}
		x.files[id] = seen{ver: ver, rows: int64(rows), gone: gone}
		b = b[16+n:]
	}
	return nil
}

func (s *indexState) groups() ([]group, error) {
	out, b := make([]group, 0, 1<<groupBits), s.Groups
	number := func() (uint64, bool) {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return 0, false
		}
		b = b[n:]
		return v, true
	}
	for len(b) > 0 {
		var g group
		var ok bool
		if g.count, ok = number(); !ok {
			return nil, errIndex
		}
		if g.count > 0 {
			if len(b) < 9 {
				return nil, errIndex
			}
			g.print = binary.LittleEndian.Uint64(b)
			b = b[8:]
			rows, ok := number()
			if !ok {
				return nil, errIndex
			}
			g.rows = int64(rows)
		}
		out = append(out, g)
	}
	if len(out) == 0 || bits.OnesCount(uint(len(out))) != 1 {
		return nil, errIndex
	}
	return out, nil
}

// listed is a file of the bucket, without its name.
type listed struct {
	id, ver  uint64
	modified int64
}

// resolve compares saved groups with the files that are in the bucket after a restart. A group
// whose fingerprint fits holds only files that were read. Otherwise it looks for new files in
// the group. When something else happened, all files of the group are read again: that costs
// time, but it repeats rows that are the same and misses nothing.
func (x *index) resolve(all []listed) error {
	if x.old == nil {
		return nil
	}
	groups, err := x.old.groups()
	if err != nil {
		return err
	}
	shift := 64 - bits.TrailingZeros(uint(len(groups)))
	slices.SortFunc(all, func(a, b listed) int { // by group, the newest first
		if ga, gb := a.id>>shift, b.id>>shift; ga != gb {
			if ga < gb {
				return -1
			}
			return 1
		}
		if a.modified != b.modified {
			if a.modified > b.modified {
				return -1
			}
			return 1
		}
		return 0
	})
	for len(all) > 0 {
		n, g := 1, all[0].id>>shift
		for n < len(all) && all[n].id>>shift == g {
			n++
		}
		x.resolveGroup(all[:n], groups[g])
		all = all[n:]
	}
	x.old = nil
	return nil
}

func (x *index) resolveGroup(files []listed, was group) {
	var sum uint64
	for _, f := range files {
		sum += fingerprint(f.id, f.ver)
	}
	known := func(files []listed) {
		for _, f := range files {
			x.files[f.id] = seen{ver: f.ver, rows: was.rows}
		}
	}
	if uint64(len(files)) == was.count && sum == was.print {
		known(files)
		return
	}
	if uint64(len(files)) > was.count {
		rest := sum
		for i := 0; uint64(len(files)-i) > was.count; i++ { // the newest files were added
			rest -= fingerprint(files[i].id, files[i].ver)
			if uint64(len(files)-i-1) == was.count && rest == was.print {
				known(files[i+1:])
				return
			}
		}
		if uint64(len(files)) == was.count+1 { // one file was added with an older time
			for i, f := range files {
				if sum-fingerprint(f.id, f.ver) == was.print {
					known(files[:i])
					known(files[i+1:])
					return
				}
			}
		}
	}
	for _, f := range files {
		if _, exact := x.files[f.id]; !exact { // not one of those that had been gone
			x.files[f.id] = seen{rows: was.rows}
		}
	}
}
