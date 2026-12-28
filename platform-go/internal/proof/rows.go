package proof

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"hash/fnv"
	"math/bits"
	"strconv"
	"strings"
)

// sum is a 128-bit checksum. Checksums of rows are added up, so their order does not matter.
type sum [2]uint64

func (s *sum) add(t sum) {
	var carry uint64
	s[0], carry = bits.Add64(s[0], t[0], 0)
	s[1], _ = bits.Add64(s[1], t[1], carry)
}

// hasher computes the checksum of one row from its values in column order.
type hasher struct{ buf []byte }

func (h *hasher) value(text string, null bool) {
	if null {
		h.buf = append(h.buf, 0)
		return
	}
	h.buf = append(h.buf, 1)
	h.buf = binary.AppendUvarint(h.buf, uint64(len(text)))
	h.buf = append(h.buf, text...)
}

func (h *hasher) done() sum {
	d := sha256.Sum256(h.buf)
	h.buf = h.buf[:0]
	return sum{binary.LittleEndian.Uint64(d[:8]), binary.LittleEndian.Uint64(d[8:16])}
}

// record is a row reduced to its key and checksum. key holds the row key's values as joinKey writes them.
type record struct {
	key        string
	sum        sum
	suppressed bool     // an erased person: must not be in the lake
	old        bool     // the lake deletes it because of its age, so it counts on neither side
	outside    bool     // older than the time that is compared, or without a time
	doc        string   // ID of the document that a vector store makes of the row
	parts      []uint64 // checksum of each column, when the plan asks for it
}

func (r record) same(o record) bool {
	return r.sum == o.sum && r.suppressed == o.suppressed && r.old == o.old
}

// joinKey turns the values of a row key into one string. splitKey is its inverse.
func joinKey(values []string) string {
	if len(values) == 1 {
		return values[0]
	}
	var b strings.Builder
	for _, v := range values {
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
	}
	return b.String()
}

func splitKey(key string, n int) []string {
	if n == 1 {
		return []string{key}
	}
	out := make([]string, 0, n)
	for key != "" {
		size, rest, _ := strings.Cut(key, ":")
		k, err := strconv.Atoi(size)
		if err != nil || k > len(rest) {
			return nil
		}
		out, key = append(out, rest[:k]), rest[k:]
	}
	return out
}

// compareKeys orders row keys. A source may order them differently, for example text under a
// language's own rules. Then the segments are made by hash.
func compareKeys(a, b string, forms []form) int {
	x, y := splitKey(a, len(forms)), splitKey(b, len(forms))
	for i, f := range forms {
		if i >= len(x) || i >= len(y) {
			break
		}
		if c := compareValues(x[i], y[i], f); c != 0 {
			return c
		}
	}
	return 0
}

func compareValues(a, b string, f form) int {
	if a == b || strings.HasPrefix(a, unreadable) || strings.HasPrefix(b, unreadable) {
		return cmp.Compare(a, b)
	}
	switch f {
	case fNumber, fMoment, fClock:
		return compareNumbers(a, b)
	case fReal64, fReal32:
		x, _ := parseReal(a, 64)
		y, _ := parseReal(b, 64)
		return cmp.Compare(x, y)
	}
	return cmp.Compare(a, b)
}

// compareNumbers compares two texts written by number.
func compareNumbers(a, b string) int {
	na, nb := strings.HasPrefix(a, "-"), strings.HasPrefix(b, "-")
	switch {
	case na && !nb:
		return -1
	case nb && !na:
		return 1
	case na:
		a, b = b[1:], a[1:]
	}
	wa, fa, _ := strings.Cut(a, ".")
	wb, fb, _ := strings.Cut(b, ".")
	return cmp.Or(cmp.Compare(len(wa), len(wb)), cmp.Compare(wa, wb), cmp.Compare(fa, fb))
}

// tally is the count and checksum of the rows in one segment.
type tally struct {
	rows int64
	sum  sum
}

func (t *tally) add(s sum) { t.rows++; t.sum.add(s) }

// segments divides a table by ranges of the row key, or by a hash of it when the source does
// not order keys the way we do.
type segments struct {
	forms    []form
	byHash   bool
	ends     []string // ranges: last key of each segment; the last segment is open unless cut is set
	cut      bool     // ranges: the source was not read to its end
	src, dst []tally
}

const hashSegments = 1 << 16

func newHashSegments(forms []form) *segments {
	return &segments{forms: forms, byHash: true, src: make([]tally, hashSegments), dst: make([]tally, hashSegments)}
}

// find returns the segment of a key, or -1 when the key is beyond what was read.
func (s *segments) find(key string) int {
	if s.byHash {
		h := fnv.New64a()
		h.Write([]byte(key))
		return int(h.Sum64() % hashSegments)
	}
	lo, hi := 0, len(s.ends)
	for lo < hi {
		mid := (lo + hi) / 2
		if compareKeys(s.ends[mid], key, s.forms) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == len(s.ends) {
		if s.cut {
			return -1
		}
		return max(lo-1, 0)
	}
	return lo
}

// differing lists the segments whose count or checksum is not the same on both sides.
func (s *segments) differing() []int {
	var out []int
	for i := range s.src {
		if s.src[i] != s.dst[i] {
			out = append(out, i)
		}
	}
	return out
}

func (s *segments) used() (n int) {
	for i := range s.src {
		if s.src[i].rows > 0 || s.dst[i].rows > 0 {
			n++
		}
	}
	return n
}

// bounds returns the keys segment i lies between: after < key <= to. Empty means open.
func (s *segments) bounds(i int) (after, to *string) {
	if i > 0 {
		after = &s.ends[i-1]
	}
	if i < len(s.ends)-1 || s.cut && i < len(s.ends) {
		to = &s.ends[i]
	}
	return after, to
}
