package proof

import (
	"encoding/json"
	"hash/fnv"
	"strings"
)

// maker turns the values of one row into a record, the same way for every source and every copy.
type maker struct {
	p      *plan
	h      hasher
	values []string
	nulls  []bool
	keys   []string
}

func newMaker(p *plan) *maker {
	return &maker{p: p, values: make([]string, len(p.columns)), nulls: make([]bool, len(p.columns)), keys: make([]string, len(p.keys))}
}

// set takes a value that is already in the form of its column.
func (m *maker) set(i int, text string, null bool) { m.values[i], m.nulls[i] = text, null }

// value takes a value as contract/README.md writes it.
func (m *maker) value(i int, v any) {
	c := &m.p.columns[i]
	switch x := v.(type) {
	case json.RawMessage:
		parsed, err := parseJSON(string(x))
		if err != nil {
			m.set(i, unreadable+string(x), false)
			return
		}
		v = parsed
	case string:
		if c.form == fNested {
			if parsed, err := parseJSON(x); err == nil {
				v = parsed
			}
		}
	}
	m.values[i], m.nulls[i] = canonAny(v, c.form, c.typ)
}

// misfits puts values back that did not fit into their column. The writer left the column empty
// and kept the original in one JSON object.
func (m *maker) misfits(raw string) {
	doc, err := parseJSON(raw)
	kept, ok := doc.(map[string]any)
	if err != nil || !ok || len(kept) == 0 {
		return
	}
	found := false
	for i := range m.p.columns {
		if !m.nulls[i] {
			continue
		}
		for name, v := range kept {
			if strings.EqualFold(m.p.chosen.nameOf(m.p.columns[i].src.name), name) || strings.EqualFold(m.p.columns[i].lake, name) {
				m.value(i, v)
				found = true
			}
		}
	}
	if found {
		m.p.misfitRows++
	}
}

// record ends the row.
func (m *maker) record() record {
	p := m.p
	for i, k := range p.keys {
		m.keys[i] = m.values[k]
	}
	r := record{key: joinKey(m.keys), old: p.aged >= 0 && p.old(m.values[p.aged])}
	if p.recent >= 0 && !p.anyAge {
		r.outside = m.nulls[p.recent] || !p.isRecent(m.values[p.recent])
	}
	if p.doc != nil {
		var version string
		r.doc, version = p.doc.of(m)
		m.h.value(version, false)
		r.sum = m.h.done()
		return r
	}
	for i, text := range m.values {
		m.h.value(text, m.nulls[i])
	}
	r.sum = m.h.done()
	if p.detail {
		r.parts = make([]uint64, len(m.values))
		for i, text := range m.values {
			if !m.nulls[i] {
				h := fnv.New64a()
				h.Write([]byte{1})
				h.Write([]byte(text))
				r.parts[i] = h.Sum64()
			}
		}
	}
	return r
}
