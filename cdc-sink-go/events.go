package main

import (
	"cmp"
	"errors"
	"fmt"

	"cdcsink/keys"
)

// Pos is a place in the source's change log (contract/README.md, "Positions"). Positions of one epoch sort in
// source order.
type Pos [3]uint64

// Mark is a position together with its epoch and the source's commit time in milliseconds.
type Mark struct {
	Epoch uint64
	Pos   Pos
	TS    int64
}

// Compare orders marks by epoch, then position. The time does not count.
func (m Mark) Compare(n Mark) int {
	return cmp.Or(cmp.Compare(m.Epoch, n.Epoch), cmp.Compare(m.Pos[0], n.Pos[0]), cmp.Compare(m.Pos[1], n.Pos[1]), cmp.Compare(m.Pos[2], n.Pos[2]))
}

func (e *Event) mark() Mark { return Mark{Epoch: e.Epoch, Pos: e.Pos} }

type Event struct {
	Op     byte   // 'I' | 'U' | 'D'
	Snap   bool   // came from the initial-load (snapshot) reader: a point-in-time read, lowest priority
	HasPos bool   // format 2: Epoch and Pos are set
	First  bool   // the running load has not written this key before (firstwrites.go)
	Task   int32  // index into TableBatch.Raws
	PK     string // identity of the row: the raw JSON token of its key value, or of all of them in key order
	PKOff  int32  // where the (first) pk token starts inside the task, and with one key column where it ends
	PKEnd  int32
	Keys   int32 // start of the spans in TableBatch.KeySpans (several key columns)
	Off    int32 // span of the "after" document inside the task (0,0 for deletes)
	End    int32
	Epoch  uint64
	Pos    Pos
	TS     int64 // commit time at the source, milliseconds
}

// TableBatch = all events of one destination table in a batch, in stream order.
type TableBatch struct {
	Schema, Table             string
	PrimaryKeys               []string // in key order, at least one
	Raws                      []string // the messages of this table; events reference them by index and offset
	Entries                   []string // stream ID of each message
	Events                    []Event
	KeySpans                  []int32 // several key columns: offset and end per column, see Event.Keys
	Steps                     string  // raw JSON of transform_steps of the first task
	SourceSchema, SourceTable string  // from the first task; empty when it does not say
	SchemaID                  int64   // newest schema_id seen; 0 means the columns are not declared
	Truncate                  bool    // empty the table before applying the events
	TruncatedAt               Mark
	Seal                      *keys.Plan // columns to store encrypted, or nil; set with the do-not-load list
	LastTS                    int64
	Counts                    opCounts

	// Set by Prepare:
	Rejected []Rejected     // messages and rows that cannot be used
	Misfits  map[string]int // values that did not fit, by column

	load      *loadID // the running load, when it is known from its start
	mixed     bool    // the table had changes before that load
	reloading bool    // the table is being loaded again
	again     bool    // an earlier try may have reached the table

	history History // of this table
	emptied string  // stream ID of the message that emptied it

	dry      bool     // only check, write no files
	keyJoins []string // what stands between two key values that follow each other: ,"name":
	keyText  []byte   // storage for keys that had to be put together
}

func (tb *TableBatch) name() string         { return tb.Schema + "." + tb.Table }
func (tb *TableBatch) after(e Event) string { return tb.Raws[e.Task][e.Off:e.End] }

// keySpan returns where the i-th key value of an event is.
func (tb *TableBatch) keySpan(e Event, i int) (off, end int32) {
	if len(tb.PrimaryKeys) == 1 {
		return e.PKOff, e.PKEnd
	}
	return tb.KeySpans[int(e.Keys)+2*i], tb.KeySpans[int(e.Keys)+2*i+1]
}

var errNoRow = errors.New("an insert or update without the row")

// scanEvents adds the events of message ti. On an error the caller drops what was added.
func (tb *TableBatch) scanEvents(ti int32, h *header) error {
	raw := tb.Raws[ti]
	many := len(tb.PrimaryKeys) > 1
	c := &scanner{s: raw[:h.evEnd], i: h.evStart}
	c.expect('[')
	for c.err == nil {
		if c.peek() == ']' {
			break
		}
		e := Event{Task: ti, Snap: h.snapshot, Epoch: h.epoch, PKOff: -1, Keys: int32(len(tb.KeySpans))}
		if many {
			for range tb.PrimaryKeys {
				tb.KeySpans = append(tb.KeySpans, -1, -1)
			}
		}
		aOff, aEnd := -1, -1
		c.expect('{')
		for c.err == nil {
			if c.peek() == '}' {
				c.i++
				break
			}
			key, _ := c.str()
			c.expect(':')
			c.ws()
			switch {
			case key == "op":
				if s := c.text(); s != "" {
					e.Op = s[0]
				}
			case key == "pk" && c.peek() == '{':
				tb.scanKey(c, &e)
			case key == "after":
				if c.peek() == 'n' {
					c.token()
				} else {
					aOff = c.i
					c.skip()
					aEnd = c.i
				}
			case key == "pos" && h.format >= 2:
				e.Pos, e.HasPos = c.pos(), true
			case key == "ts" && h.format >= 2:
				e.TS = int64(c.uint())
				tb.LastTS = max(tb.LastTS, e.TS)
			default:
				c.skip()
			}
			if c.peek() == ',' {
				c.i++
			}
		}
		if c.peek() == ',' {
			c.i++
		}
		if c.err != nil {
			return c.err
		}
		if h.format >= 2 && !e.HasPos {
			return errors.New("event without a position")
		}
		if !tb.hasKey(e) && aOff >= 0 { // fallback: the key inside the document
			sub := &scanner{s: raw[:aEnd], i: aOff}
			if sub.peek() == '{' {
				tb.scanKey(sub, &e)
			}
		}
		if !tb.hasKey(e) {
			return fmt.Errorf("event without primary key %q", tb.PrimaryKeys)
		}
		switch e.Op {
		case 'D', 'd':
			e.Op = 'D'
		case 'I', 'i', 'U', 'u', 'C', 'c', 'R', 'r': // c and r: "create" and "read" of other producers
			if aOff < 0 {
				if h.format >= 2 {
					return errNoRow
				}
				continue // format 1 sends these for documents that were deleted before they could be read
			}
			e.Off, e.End = int32(aOff), int32(aEnd)
			if e.Op == 'U' || e.Op == 'u' {
				e.Op = 'U'
			} else {
				e.Op = 'I'
			}
		default:
			return errors.New("event with an unknown op")
		}
		e.PK = tb.identity(raw, e)
		if many {
			e.PKOff = tb.KeySpans[e.Keys]
		}
		tb.Events = append(tb.Events, e)
	}
	return c.err
}

// within reports whether the event was read from raw[start:end] of its message.
func (e *Event) within(start, end int) bool { return int(e.PKOff) >= start && int(e.PKOff) < end }

func (tb *TableBatch) scanKey(c *scanner, e *Event) {
	if len(tb.PrimaryKeys) == 1 {
		off, end := c.findKey(tb.PrimaryKeys[0])
		e.PKOff, e.PKEnd = int32(off), int32(end)
		return
	}
	c.findKeys(tb.PrimaryKeys, tb.KeySpans[e.Keys:])
}

func (tb *TableBatch) hasKey(e Event) bool {
	if len(tb.PrimaryKeys) == 1 {
		return e.PKOff >= 0
	}
	for i := int(e.Keys); i < len(tb.KeySpans); i += 2 {
		if tb.KeySpans[i] < 0 {
			return false
		}
	}
	return true
}

// identity returns text that is the same for the same key, whatever the order of the key columns in the message:
// the values in key order, joined as in compact JSON. Messages normally have exactly that, so it is a piece of the
// message and costs no allocation.
func (tb *TableBatch) identity(raw string, e Event) string {
	if len(tb.PrimaryKeys) == 1 {
		return raw[e.PKOff:e.PKEnd]
	}
	if tb.keyJoins == nil {
		for _, k := range tb.PrimaryKeys {
			tb.keyJoins = append(tb.keyJoins, `,"`+k+`":`)
		}
	}
	spans := tb.KeySpans[e.Keys:]
	inPlace := true
	for i := 1; i < len(tb.PrimaryKeys) && inPlace; i++ {
		from, to := spans[2*i-1], spans[2*i]
		inPlace = from < to && raw[from:to] == tb.keyJoins[i]
	}
	if inPlace {
		return raw[spans[0]:spans[len(spans)-1]]
	}
	start := len(tb.keyText)
	for i, join := range tb.keyJoins {
		if i > 0 {
			tb.keyText = append(tb.keyText, join...)
		}
		tb.keyText = append(tb.keyText, raw[spans[2*i]:spans[2*i+1]]...)
	}
	// When keyText grows, earlier identities keep pointing into the old array, which stays as it was.
	return unsafeString(tb.keyText[start:len(tb.keyText):len(tb.keyText)])
}

// replaces reports whether e, which arrived after old, is the newer state of the same row. A snapshot row is a
// point-in-time read of the source, so any CDC event for the key is at least as new. Two CDC events are ordered by
// position when the source sends one, and by arrival otherwise.
func (e *Event) replaces(old *Event) bool {
	if e.Snap != old.Snap {
		return old.Snap
	}
	if !e.HasPos || !old.HasPos {
		return true
	}
	return Mark{Epoch: e.Epoch, Pos: e.Pos}.Compare(Mark{Epoch: old.Epoch, Pos: old.Pos}) >= 0
}

// Compact keeps ONE event per primary key, the newest one. Surviving keys keep the order of their winning event.
func Compact(evs []Event) []Event {
	win := make(map[string]int32, len(evs))
	for i := range evs {
		w, ok := win[evs[i].PK]
		if !ok || evs[i].replaces(&evs[w]) {
			win[evs[i].PK] = int32(i)
		}
	}
	out := make([]Event, 0, len(win))
	for i := range evs {
		if win[evs[i].PK] == int32(i) {
			out = append(out, evs[i])
		}
	}
	return out
}
