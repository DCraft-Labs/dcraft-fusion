package oracle

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

// window is what one part of the log brought.
type window struct {
	r     *reader
	mu    sync.Mutex    // for done
	done  pile          // the keys of committed transactions, in the order of the commits
	more  chan struct{} // see ripe
	last  contract.Pos
	reset []string // tables that were emptied
	ask   map[string]*asks
}

// asks is made once for each table, and again when the table was described anew.
func (w *window) asks(k string) *asks {
	a := w.ask[k]
	if a == nil || a.of != w.r.known[k] {
		if w.ask == nil {
			w.ask = map[string]*asks{}
		}
		a = w.r.asks(k)
		w.ask[k] = a
	}
	return a
}

// lines reads the texts on several processors and then takes the lines in their order.
func (w *window) lines(some []line) error {
	w.r.shape.RLock()
	defer w.r.shape.RUnlock()
	for _, k := range w.r.order {
		w.asks(k)
	}
	spread.Each(len(some), 50, func(i int) {
		l := &some[i]
		if k, ours := w.r.find(*l); ours && !l.undone && l.table != "-" && (l.op == opInsert || l.op == opDelete || l.op == opUpdate && l.sql != "") {
			l.ready = w.ask[k].parse(*l, w.r.charset)
		}
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, l := range some {
		if err := w.line(l); err != nil {
			return err
		}
	}
	w.ripe()
	return nil
}

// line takes one line of the log. Commits come in their order, and every change comes before the
// end of its transaction. But a change with large objects can come later than its SCN says.
func (w *window) line(l line) error {
	switch l.op {
	case opMissing:
		return connect.Lost(errors.New("a part of the log is missing (LogMiner reports MISSING_SCN). Load this source again"))
	case opCommit:
		return w.end(l, !l.undone)
	case opRollback:
		return w.end(l, false)
	case opDDL:
		return w.ddl(l)
	}
	if l.undone { // it takes back a change of its transaction
		return w.undone(l)
	}
	k, ok := w.r.find(l)
	if !ok || l.table == "-" { // 54 and 55 come with every DDL and are about no row
		return nil
	}
	switch l.op {
	case opInsert, opDelete, opUpdate, opLobWrite, opLobTrim, opLobErase, opXML:
		return w.change(l, k)
	case opUnknown:
		return connect.Fatal(fmt.Errorf("LogMiner cannot read a change of %s: a type of its columns is not supported in the log. Remove the table from the connection", w.r.known[k]))
	}
	return connect.Fatal(fmt.Errorf("the log has the operation %d for %s, which this version does not know", l.op, w.r.known[k]))
}

func (r *reader) find(l line) (string, bool) {
	for _, k := range r.order {
		if r.known[k].id == l.object {
			return k, true
		}
	}
	k := tableKey(l.schema, l.table)
	_, ok := r.wanted[k]
	return k, ok
}

// change keeps the keys of the changed row until its transaction ends.
func (w *window) change(l line, k string) error {
	r := w.r
	t, p := r.known[k], r.st.Tables[k]
	old := w.asks(k).old
	pl, err := w.pile(l)
	if err != nil {
		return err
	}
	if l.op == opUpdate && l.sql == "" { // XML that is replaced: the next line of this kind has the key
		if pl.blank == nil {
			pl.blank = map[int]bool{}
		}
		pl.blank[r.number[k]] = true
		return nil
	}
	if l.op == opXML {
		delete(pl.blank, r.number[k])
	}
	got := l.ready
	if got == nil {
		got = w.asks(k).parse(l, r.charset)
	}
	if got.err != nil {
		return connect.Fatal(fmt.Errorf("%s: %w", t, got.err))
	}
	numbered := false
	pick := func(from, otherwise map[string]literal) ([]string, error) {
		out := make([]string, len(t.keys))
		for i, name := range t.keys {
			v, ok := from[name]
			if !ok {
				if v, ok = from[old[i]]; ok {
					numbered = true
				}
			}
			if !ok && otherwise != nil {
				if v, ok = otherwise[name]; !ok {
					if v, ok = otherwise[old[i]]; ok {
						numbered = true
					}
				}
			}
			if !ok {
				if l.mismatch {
					return nil, connect.Lost(fmt.Errorf("%s was changed more than once while it was not followed, and its older log cannot be read any more. Load this source again", t))
				}
				return nil, connect.Lost(fmt.Errorf("a change of %s was logged without its key. Run: %s. Then load this source again", t, t.logging()))
			}
			var err error
			if out[i], err = t.column(name).keyText(v, r.charset); err != nil {
				return nil, connect.Fatal(fmt.Errorf("%s: %w", t, err))
			}
		}
		return out, nil
	}
	var keys [][]string
	if l.op != opInsert {
		before, err := pick(got.before, nil)
		if err != nil {
			return err
		}
		keys = append(keys, before)
	}
	if l.op == opInsert || l.op == opUpdate && len(got.after) > 0 {
		after, err := pick(got.after, got.before)
		if err != nil {
			return err
		}
		if len(keys) == 0 || !slices.Equal(keys[0], after) {
			keys = append(keys, after)
		}
	}
	if numbered && r.passed[k] && !slices.Equal(p.Places, t.places()) {
		return connect.Lost(fmt.Errorf("%s was changed more than once in a short time, and the log between cannot be read any more. Load this source again", t))
	}
	for _, values := range keys {
		if err := pl.add(key{Table: r.number[k], Values: values, Row: got.row, Shape: w.asks(k).shape}); err != nil {
			return err
		}
	}
	return nil
}

// undone notes that a transaction took back a part of itself, such as an insert that a later one replaces.
func (w *window) undone(l line) error {
	id, seq, err := slot(l.xid)
	if err != nil {
		return err
	}
	if p := w.r.open[id]; p != nil && (p.seq == seq || p.seq == unsure || seq == unsure) {
		p.undone = true
	}
	return nil
}

// slot is the part of a transaction number that LogMiner always knows: undo segment and slot.
// The rest can be FFFFFFFF until the end.
func slot(xid string) (string, string, error) {
	if len(xid) != 16 {
		return "", "", errors.New("a line of the log has no transaction")
	}
	return xid[:8], xid[8:], nil
}

const unsure = "FFFFFFFF"

func (w *window) pile(l line) (*pile, error) {
	id, seq, err := slot(l.xid)
	if err != nil {
		return nil, err
	}
	p := w.r.open[id]
	if p != nil && p.seq != seq && p.seq != unsure && seq != unsure {
		// The slot is used again, so the former transaction is over, though the log did not say
		// how. Looking at its rows is right in either case.
		if err := w.keep(l, id, p); err != nil {
			return nil, err
		}
		p = nil
	}
	if p == nil {
		p = &pile{seq: seq, first: l.scn}
		w.r.open[id] = p
	}
	if p.seq == unsure {
		p.seq = seq
	}
	return p, nil
}

// after numbers what has the same position, and never goes back.
func (w *window) after(pos contract.Pos) contract.Pos {
	if pos[2] = 0; pos.Compare(w.last) <= 0 {
		pos = w.last
	}
	pos[2]++
	w.last = pos
	return pos
}

// keep moves the keys of a transaction to those that will be sent.
func (w *window) keep(l line, id string, p *pile) error {
	pos, err := l.position()
	if err != nil {
		return err
	}
	delete(w.r.open, id)
	defer p.close()
	if l.scn <= w.r.st.At { // it was sent before the restart
		return nil
	}
	for n := range p.blank {
		return connect.Lost(fmt.Errorf("a change of %s was logged without its key, in a form that this version does not know. Load this source again", w.r.known[w.r.order[n]]))
	}
	return p.each(func(k key) error {
		if k.Pos, k.At = w.after(pos), l.at.UnixMilli(); p.undone {
			k.Row = nil
		}
		return w.done.add(k)
	})
}

// end handles a commit or rollback.
func (w *window) end(l line, committed bool) error {
	id, seq, err := slot(l.xid)
	if err != nil {
		return err
	}
	p := w.r.open[id]
	if p == nil {
		return nil
	}
	if !committed && (p.seq == seq || p.seq == unsure || seq == unsure) {
		delete(w.r.open, id)
		p.close()
		return nil
	}
	return w.keep(l, id, p)
}

var (
	quotes = regexp.MustCompile(`"[^"]*"|'[^']*'|/\*[\s\S]*?\*/|--[^\n]*`)
	lost   = regexp.MustCompile(`\b(DROP|TRUNCATE|EXCHANGE|SPLIT|MERGE|COALESCE)\s+(SUB)?PARTITIONS?\b|\bMODIFY\s+PARTITION\s+BY\b`)
	empty  = regexp.MustCompile(`^\s*TRUNCATE\s+TABLE\b`)
	down   = regexp.MustCompile(`\bCASCADE\b`)
)

// ddl handles statements that remove rows without a word about each of them.
func (w *window) ddl(l line) error {
	r := w.r
	pos, err := l.position()
	if err != nil {
		return err
	}
	sql := strings.ToUpper(quotes.ReplaceAllString(l.sql, "x"))
	k, ours := r.find(l)
	if ours {
		r.passed[k] = true
	}
	if l.scn <= r.st.At {
		return nil
	}
	clear := func(k string, refill bool) error {
		if !slices.Contains(w.reset, k) {
			w.reset = append(w.reset, k)
		}
		return w.done.add(key{Table: r.number[k], Pos: w.after(pos), At: l.at.UnixMilli(), Emptied: true, Refill: refill})
	}
	truncated := empty.MatchString(sql)
	if ours && (truncated || lost.MatchString(sql)) {
		if err := clear(k, !truncated); err != nil {
			return err
		}
	}
	if truncated && down.MatchString(sql) {
		// Oracle also empties the tables that refer to this one, and does not say which.
		for _, other := range r.order {
			if (!ours || other != k) && r.known[other].cascades {
				if err := clear(other, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
