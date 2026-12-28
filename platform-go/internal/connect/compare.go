package connect

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"

	"dcraft/platform/internal/contract"
)

// This file is what the comparison of a copy with its source (internal/proof) needs from connectors.

// Stored is a table as it is at a destination now, also one that another tool made.
type Stored struct {
	Schema, Name string // as they are written there
	Columns      []StoredColumn
	Note         string // for people, for example how old versions of rows were left out
}

// StoredColumn has the type of this package that comes closest. Type "" means that its values
// cannot be read as text.
type StoredColumn struct {
	Column
	Native string // the type as the destination calls it
}

// Reading asks for rows of a stored table.
type Reading struct {
	Table   *Stored
	Columns []StoredColumn
	// First limits the rows to these values of a column, given as the SHA-256 (hex) of its text.
	// So no key gets into the query history of the destination. A reader may give more rows.
	First  *StoredColumn
	Hashes []string
	// Since limits the rows to those with a time from this moment on. A reader may give more rows.
	Since *Since
}

// Since is a limit for a column with a date or a time.
type Since struct {
	Column StoredColumn
	At     time.Time
}

// Readable is a destination that can read a table back.
type Readable interface {
	// Stored looks the table up. Letter case only matters when two tables differ in nothing else.
	// nil means that there is no such table.
	Stored(ctx context.Context, schema, name string) (*Stored, error)
	// Named is how the writer of this destination writes a column name of the source.
	Named(column string) string
}

// TextReader gives values as text: numbers in decimal, times in UTC as ISO 8601, binary values as
// base64, nested ones as JSON. nil is NULL.
type TextReader interface {
	Readable
	ReadRows(ctx context.Context, r Reading, each func([][]byte) error) error
}

// ArrowReader gives record batches, which are only valid during the call.
type ArrowReader interface {
	Readable
	Shape(t *Stored) *arrow.Schema
	ReadBatches(ctx context.Context, r Reading, each func(arrow.RecordBatch) error) error
}

// Traits say what reading a table of a source again means.
type Traits struct {
	Repeats bool   // the same key can come several times, and the last one counts
	Forgets string // why the source may not have rows any more that a right copy still has, or ""
}

// Mark is what a source has at one moment. Passed tells whether its reader has brought all of that.
type Mark interface {
	Passed(ctx context.Context, state json.RawMessage, safe contract.Pos) (bool, error)
	String() string
}

// Comparable is a source whose tables can be compared with their copies.
type Comparable interface {
	Source
	Traits(ctx context.Context, w Wanted) (Traits, error)
	Mark(ctx context.Context, w Wanted) (Mark, error)
}

// Finder is a database, which can read single rows and loads tables apart from its log. keys and rows are written as contract/README.md
// says. A key without a row is left out of the answer.
type Finder interface {
	Find(ctx context.Context, w Wanted, keys []map[string]any) ([]map[string]any, error)
}

// UpTo is the mark of a source with a change log.
type UpTo contract.Pos

func (u UpTo) Passed(_ context.Context, _ json.RawMessage, safe contract.Pos) (bool, error) {
	return safe.Compare(contract.Pos(u)) >= 0, nil
}

func (u UpTo) String() string { return fmt.Sprint(contract.Pos(u)) }

// SourceState is what Feed.Save stored: the state of the connector, and how far it is.
func SourceState(raw json.RawMessage) (state json.RawMessage, safe contract.Pos, err error) {
	var s saved
	if len(raw) > 0 {
		err = json.Unmarshal(raw, &s)
	}
	return s.Source, s.Safe, err
}

// OpenComparable opens a source to read it beside its running reader. It never moves the place of
// that reader.
func OpenComparable(ctx context.Context, kind string, s Settings) (Comparable, error) {
	s = maps.Clone(s)
	delete(s, "group") // Kafka: the offsets of the consumer group belong to the reader
	src, err := openSource(ctx, kind, s)
	if err != nil {
		return nil, err
	}
	c, ok := src.(Comparable)
	if !ok {
		_ = src.Close()
		return nil, Fatal(fmt.Errorf("sources of the type %q cannot be compared: this product reads them only through an API that counts every call", kind))
	}
	return c, nil
}

// whole receives a table that is read from its start to its end.
type whole struct {
	columns func(Table)
	each    func([]Change) error
	loads   bool // the source loads tables apart from its log, whose changes are left out
}

func (w *whole) take(load bool, rows []Change) error {
	if w.loads && !load {
		return nil
	}
	return w.each(rows)
}

// ReadWhole reads all rows of a table the way a first load does, and sends them nowhere. columns
// is called before the first rows, and again when a column was added. Rows that change meanwhile
// can come in their old or their new state.
func ReadWhole(ctx context.Context, src Source, w Wanted, columns func(Table), each func([]Change) error) error {
	_, loads := src.(Finder) // a database; topics and files have no log beside their rows
	s := &sample{whole: &whole{columns: columns, each: each, loads: loads}}
	f := &Feed{sample: s, stop: func() {}, alive: func() {}, a: assignment{Epoch: 1, Tables: []assigned{{Schema: w.Schema, Name: w.Name,
		Keys: w.Keys, Cursor: w.Cursor, Routes: []route{{ConnectionID: "compare", Keys: w.Keys}}}}}}
	f.settle()
	err := src.Read(ctx, f)
	switch {
	case s.ended:
		return nil
	case err == nil:
		return errors.New("the source stopped before the end of the table")
	}
	return err
}

// HashList writes the hashes of a Reading for the IN of a query. Nothing but hashes gets through.
func HashList(hashes []string) (string, error) {
	quoted := make([]string, len(hashes))
	for i, h := range hashes {
		if raw, err := hex.DecodeString(h); err != nil || len(raw) != 32 {
			return "", errors.New("a hash of a key is not valid")
		}
		quoted[i] = "'" + h + "'"
	}
	if len(quoted) == 0 {
		return "''", nil
	}
	return strings.Join(quoted, ", "), nil
}
