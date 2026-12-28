package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Message types (contract/README.md, "Message types"). Format 1 sends only the first two.
const (
	typeRows             = "cdc_transform"
	typeSnapshotBegin    = "snapshot_begin"
	typeSnapshotComplete = "snapshot_complete"
	typeSchemaChange     = "schema_change"
	typeTruncate         = "truncate"
	typeHeartbeat        = "heartbeat"
)

// errNextBatch: the message is fine but must not share a batch with the messages before it.
var errNextBatch = errors.New("the message has to start a new batch")

// errReplay: the message asks for a dead letter, which gets a batch of its own.
var errReplay = errors.New("a request to send a message again cannot itself be sent again")

// Batch collects stream entries until they are written together.
type Batch struct {
	Tables           map[string]*TableBatch // by destination "schema.table"
	IDs              []string               // entries to acknowledge once everything is committed
	Events           int
	Snapshot         bool                 // it has rows of an initial load
	SnapshotBegin    bool                 // rows of an initial load follow; it comes before all rows of the batch
	SnapshotComplete bool                 // the initial load has finished
	Reload           map[string]reloading // lake tables that are loaded again from here on (reload.go)
	Safe             Mark                 // newest safe_pos: every change up to it is in this batch or an earlier one

	More bool // it becomes visible together with the next batch (together.go)
	Cut  Mark // set on the last batch of a step: between two transactions, and every change up to it is in the step

	history   map[string]History // of all tables, when the batch was read
	cut       Mark               // newest safe_pos that lies between two transactions
	truncates map[string]Mark    // entries that empty a table

	aside  []deadLetter // messages that cannot be used at all
	guard  *guardChange // what it changes in the guards, stored when it is acknowledged
	replay *replay      // set when it is a dead letter sent again
}

func newBatch() *Batch { return &Batch{Tables: map[string]*TableBatch{}} }

// header is everything in a message except its events.
type header struct {
	format                                        int
	typ, schema, table, srcSchema, srcTable, dest string
	steps                                         string
	keys                                          []string
	schemaID                                      int64
	epoch                                         uint64
	safe                                          Pos
	hasSafe, snapshot, force, reload              bool
	letter                                        string
	evStart, evEnd                                int // span of the "events" list, -1 when there is none
}

func parseHeader(raw string) (h header, err error) {
	h.format, h.evStart = 1, -1
	oldKey := ""
	c := &scanner{s: raw}
	c.expect('{')
	for c.err == nil {
		if c.peek() == '}' {
			break
		}
		key, _ := c.str()
		c.expect(':')
		c.ws()
		start := c.i
		if c.peek() == 'n' { // null: the same as not sent
			c.token()
			key = ""
		}
		switch key {
		case "":
		case "format":
			h.format = int(c.uint())
		case "events":
			h.evStart = start
			c.skip()
			h.evEnd = c.i
		case "type":
			h.typ = c.text()
		case "snapshot":
			h.snapshot = c.token() == "true"
		case "source_schema", "source_table": // informational: anything but a string is ignored
			if c.peek() != '"' {
				c.skip()
			} else if key == "source_schema" {
				h.srcSchema = c.text()
			} else {
				h.srcTable = c.text()
			}
		case "dest_schema":
			h.schema = c.text()
		case "dest_table":
			h.table = c.text()
		case "destination":
			c.skip()
			h.dest = raw[start:c.i]
		case "primary_key":
			oldKey = c.text()
		case "primary_keys":
			h.keys = c.strings()
		case "schema_id":
			h.schemaID = int64(c.uint())
		case "epoch":
			h.epoch = c.uint()
		case "safe_pos":
			h.safe, h.hasSafe = c.pos(), true
		case "reload":
			h.reload = c.token() == "true"
		case "letter":
			h.letter = c.text()
		case "force":
			h.force = c.token() == "true"
		case "transform_steps":
			c.skip()
			h.steps = raw[start:c.i]
		default:
			c.skip()
		}
		if c.peek() == ',' {
			c.i++
		}
	}
	if len(h.keys) == 0 && oldKey != "" {
		h.keys = strings.Split(oldKey, ",") // format 1 joins several key columns with commas
	}
	return h, c.err
}

// Add puts one stream entry into the batch without decoding its documents. errNextBatch asks for a new batch; any
// other error means the message cannot be used, and the batch is as it was before.
func (b *Batch) Add(id, raw string) error {
	if b.SnapshotComplete {
		return errNextBatch // what follows may belong to the next load
	}
	if raw == "" {
		return errors.New("entry without a message")
	}
	h, err := parseHeader(raw)
	if err != nil {
		return err
	}
	if h.format < 1 || h.format > 2 {
		return fmt.Errorf("event format %d is not known", h.format)
	}
	switch h.typ {
	case typeSnapshotBegin:
		if len(b.Tables) > 0 {
			return errNextBatch // the changes before it are older than the rows that will be loaded
		}
		b.SnapshotBegin = true
		if h.reload && h.table != "" {
			for _, name := range targetsOf(h.name(), h.schema, h.steps) {
				if b.Reload == nil {
					b.Reload = map[string]reloading{}
				}
				if b.Reload[name].id == "" || h.epoch > b.Reload[name].epoch {
					b.Reload[name] = reloading{id: id, epoch: h.epoch}
				}
			}
		}
	case typeSnapshotComplete:
		b.SnapshotComplete = true
	case typeHeartbeat, typeSchemaChange:
		// Both only move the position. The rows after a schema change name the new schema themselves (schema_id).
	case typeReplay:
		return errReplay
	case typeRows, "", typeTruncate:
		if err := b.addTable(id, raw, &h); err != nil {
			return err
		}
	default:
		return errors.New("message type is not known")
	}
	b.IDs = append(b.IDs, id)
	if h.hasSafe {
		safe := Mark{Epoch: h.epoch, Pos: h.safe}
		if safe.Compare(b.Safe) > 0 {
			b.Safe = safe
		}
		if h.typ == typeTruncate { // its safe_pos is its own place, which can be inside a transaction
			if b.truncates == nil {
				b.truncates = map[string]Mark{}
			}
			b.truncates[id] = safe
		} else if safe.Compare(b.cut) > 0 {
			b.cut = safe
		}
	}
	return nil
}

// name is the destination table, or "" when the message has none.
func (h *header) name() string {
	if h.table == "" {
		return ""
	}
	if h.schema == "" {
		if h.schema = extractDestNamespace(h.dest); h.schema == "" {
			h.schema = "public"
		}
	}
	return h.schema + "." + h.table
}

// setAside keeps a message that cannot be used, in its place between the others.
func (b *Batch) setAside(id, raw string, err error) {
	d := deadLetter{entry: id, reason: err.Error(), message: raw}
	if h, err := parseHeader(raw); err == nil {
		d.table = h.name()
	}
	b.IDs, b.aside = append(b.IDs, id), append(b.aside, d)
}

func (b *Batch) addTable(id, raw string, h *header) error {
	rows := h.typ != typeTruncate
	switch {
	case h.table == "":
		return errors.New("message without a destination table")
	case rows && len(h.keys) == 0:
		return errors.New("message without primary keys")
	case rows && h.evStart < 0:
		return errors.New("message without events")
	case !rows && !h.hasSafe:
		return errors.New("truncate without a position")
	}
	name := h.name()
	tb, known := b.Tables[name]
	if known {
		// One batch is one commit per table: it cannot hold two sets of keys or steps, nor rows from before a truncate.
		if !rows || tb.PrimaryKeys == nil || !slices.Equal(tb.PrimaryKeys, h.keys) || tb.Steps != h.steps {
			return errNextBatch
		}
	} else {
		tb = &TableBatch{Schema: h.schema, Table: h.table, PrimaryKeys: h.keys, Steps: h.steps, SourceSchema: h.srcSchema, SourceTable: h.srcTable}
	}
	if !rows {
		tb.emptied = id
		tb.Truncate, tb.TruncatedAt = true, Mark{Epoch: h.epoch, Pos: h.safe}
	}
	if rows {
		nEvents, nSpans, lastTS := len(tb.Events), len(tb.KeySpans), tb.LastTS
		tb.Raws, tb.Entries = append(tb.Raws, raw), append(tb.Entries, id)
		if err := tb.scanEvents(int32(len(tb.Raws)-1), h); err != nil {
			tb.Events, tb.KeySpans, tb.LastTS = tb.Events[:nEvents], tb.KeySpans[:nSpans], lastTS
			tb.Raws, tb.Entries = tb.Raws[:len(tb.Raws)-1], tb.Entries[:len(tb.Entries)-1]
			return err
		}
		b.Events += len(tb.Events) - nEvents
		b.Safe.TS = max(b.Safe.TS, tb.LastTS)
		b.Snapshot = b.Snapshot || h.snapshot
	}
	if h.schemaID != 0 {
		tb.SchemaID = h.schemaID
	}
	b.Tables[name] = tb
	return nil
}
