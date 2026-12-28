package salesforce

import (
	"slices"
	"strings"
)

// ledger remembers how many shares hang on each record. Salesforce tells about new shares but
// promises nothing about removed ones, so the only quick sign of a removal is that the number of
// shares is smaller than the ledger says. It lives in memory: 20 bytes for each record.
type ledger struct {
	rows  []entry // sorted by ID, without zeros
	fresh map[recordID]uint32
}

type entry struct {
	id recordID
	n  uint32
}

type recordID [15]byte // the last three characters of a long ID only repeat its capitals

func short(id string) (r recordID) { copy(r[:], id); return r }

func compareID(a, b recordID) int { return strings.Compare(string(a[:]), string(b[:])) }

// set notes the number of shares of one record.
func (l *ledger) set(id string, n int) {
	if l.fresh == nil {
		l.fresh = map[recordID]uint32{}
	}
	l.fresh[short(id)] = uint32(n)
}

func (l *ledger) get(id string) int {
	key := short(id)
	if n, ok := l.fresh[key]; ok {
		return int(n)
	}
	if i, ok := slices.BinarySearchFunc(l.rows, key, func(e entry, k recordID) int { return compareID(e.id, k) }); ok {
		return int(l.rows[i].n)
	}
	return 0
}

// settle brings the new numbers into the sorted list.
func (l *ledger) settle() {
	if len(l.fresh) == 0 {
		return
	}
	l.rows = slices.DeleteFunc(l.rows, func(e entry) bool { _, again := l.fresh[e.id]; return again })
	for id, n := range l.fresh {
		if n > 0 {
			l.rows = append(l.rows, entry{id, n})
		}
	}
	slices.SortFunc(l.rows, func(a, b entry) int { return compareID(a.id, b.id) })
	l.fresh = nil
}

// span is a range of records: from the ID low, below the ID high. Empty means no limit.
type span struct {
	low, high string
	from, to  int // the same range in the ledger
	want      int // shares in it
}

func (l *ledger) whole() span { return l.span(0, len(l.rows), "", "") }

func (l *ledger) span(from, to int, low, high string) span {
	s := span{low: low, high: high, from: from, to: to}
	for _, e := range l.rows[from:to] {
		s.want += int(e.n)
	}
	return s
}

// split cuts a range into parts with about the same number of records. Together the parts still
// cover the whole range, with records that are not in the ledger.
func (l *ledger) split(s span, parts int) []span {
	parts = max(1, min(parts, s.to-s.from))
	out := make([]span, 0, parts)
	low, from := s.low, s.from
	for i := 1; i <= parts; i++ {
		to, high := s.from+(s.to-s.from)*i/parts, s.high
		if i < parts {
			high = string(l.rows[to].id[:])
		}
		out = append(out, l.span(from, to, low, high))
		low, from = high, to
	}
	return out
}

// where is the condition of a range for SOQL. The IDs come from the ledger, which only takes IDs.
func (s span) where(field string) string {
	var out []string
	if s.low != "" {
		out = append(out, field+" >= '"+s.low+"'")
	}
	if s.high != "" {
		out = append(out, field+" < '"+s.high+"'")
	}
	if len(out) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(out, " AND ")
}
