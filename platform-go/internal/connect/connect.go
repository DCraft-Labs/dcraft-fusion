// Package connect is the base for every source and destination that has no worker of its own.
//
// A connector is one small folder below this one. It registers itself and only talks to its own
// system. This package does the rest: messages, first loads, saved positions, order, retries,
// alerts and keeping erased people out. docs/platform/CONNECTORS.md explains how to write one.
package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
)

// Settings are what a person entered for a source or destination, secrets included. Never log them.
type Settings map[string]any

func (s Settings) Str(key string) string {
	switch v := s[key].(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

func (s Settings) Int(key string, otherwise int) int {
	if n, err := strconv.Atoi(s.Str(key)); err == nil {
		return n
	}
	return otherwise
}

func (s Settings) Bool(key string, otherwise bool) bool {
	if b, err := strconv.ParseBool(s.Str(key)); err == nil {
		return b
	}
	return otherwise
}

// Need returns an error that names the settings that are missing.
func (s Settings) Need(keys ...string) error {
	var missing []string
	for _, k := range keys {
		if s.Str(k) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return Fatal(fmt.Errorf("these settings are missing: %s", strings.Join(missing, ", ")))
	}
	return nil
}

// Column types, as in contract/README.md ("How values are written").
const (
	Boolean     = "boolean"
	Int         = "int"
	Long        = "long"
	Float       = "float"
	Double      = "double"
	Decimal     = "decimal"
	Date        = "date"
	Time        = "time"
	Timestamp   = "timestamp"
	Timestamptz = "timestamptz"
	String      = "string"
	Binary      = "binary"
	Struct      = "struct"
	List        = "list"
)

type Column struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Nullable  bool   `json:"nullable"`
	Precision *int   `json:"precision,omitempty"`
	Scale     *int   `json:"scale,omitempty"`
}

// Table is a table, collection, topic, folder or kind of object at a source.
type Table struct {
	Schema  string   `json:"schema"`
	Name    string   `json:"name"`
	Columns []Column `json:"columns"`
	Keys    []string `json:"keys"` // never empty: a source without keys must make one, such as topic, partition and offset
	Rows    *int64   `json:"rows,omitempty"`
}

// Change is one row change. Values are written as contract/README.md says: decimals, dates and
// times as text, binary as base64 text, nested values as objects and lists.
type Change struct {
	Op  string         // INSERT, UPDATE or DELETE
	Key map[string]any // the key columns; for a changed key send a DELETE of the old one first
	Row map[string]any // the whole row; empty for DELETE. Never an incomplete row
	Pos contract.Pos   // must not go back within an epoch
	TS  int64          // commit time at the source, in milliseconds
}

// OnlyOwnKeys is for sources whose changes hold only the table's own key. With other keys, a
// change of a key would leave the old row behind.
func (w Wanted) OnlyOwnKeys(own []string) error {
	if len(w.Keys) == 0 || sameNames(w.Keys, own) {
		return nil
	}
	return Fatal(fmt.Errorf("%s.%s must be copied with its own key (%s). Choose these key columns in the connection", w.Schema, w.Name, strings.Join(own, ", ")))
}

// Source is an opened source.
type Source interface {
	// Check tests the login and every right that Read needs. Its error is shown to a person.
	Check(ctx context.Context) error
	Discover(ctx context.Context) ([]Table, error)
	// Read loads the tables of the feed that are not loaded yet, then follows changes until ctx
	// ends. Any error stops the source, is shown to a person, and Read is called again later.
	// A failed read is an error, never "no more rows".
	Read(ctx context.Context, f *Feed) error
	Close() error
}

// Target is one table at a destination.
type Target struct {
	Schema, Name string
	// Columns include _cdc_misfits, the text of values that did not fit. It grows, never shrinks.
	Columns []Column
	Keys    []string
	Mark    string // of the reload under way, or "". See Reloader
}

// Row is the newest state of one key. Values line up with Target.Columns and hold nil, bool,
// int64, float64, string (also decimals and time of day), time.Time, []byte, or
// json.RawMessage for nested values.
type Row struct {
	Key    []any // lines up with Target.Keys
	Values []any // nil when Delete
	Delete bool
	TS     int64 // clock of the source or the worker. Never use it to decide which change is newer

	// Which change is newer: the higher Epoch, then the higher Pos. Equal means the same change
	// again, or rows of the same first load. Loaded rows have the position at which their load began.
	Epoch uint64
	Pos   contract.Pos
}

// Destination is an opened destination. The calls for one connection never overlap.
type Destination interface {
	Check(ctx context.Context) error
	// Prepare creates the table, or adds the columns it does not have yet. It is called once per
	// start and again when the columns changed.
	Prepare(ctx context.Context, t *Target) error
	// Apply writes one batch. Each key appears once. The same batch can arrive again after a
	// failure, so writing twice must give the same rows. The rows must be stored when it returns.
	Apply(ctx context.Context, t *Target, rows []Row) error
	Truncate(ctx context.Context, t *Target) error
	Close() error
}

// Eraser is a destination that can remove a person. values are the person's IDs as text; the
// comparison ignores case and surrounding spaces. It returns the number of rows that are gone.
// Privacy erasure refuses to call a destination without it "erased".
type Eraser interface {
	Erase(ctx context.Context, t *Target, column string, values []string) (int64, error)
}

type (
	OpenSource      func(ctx context.Context, s Settings) (Source, error)
	OpenDestination func(ctx context.Context, s Settings) (Destination, error)
)

var (
	sources      = map[string]OpenSource{}
	destinations = map[string]OpenDestination{}
)

// RegisterSource is called from a connector's init. kind is the connector_type.
func RegisterSource(kind string, open OpenSource) {
	if _, twice := sources[kind]; twice {
		panic("two sources called " + kind)
	}
	sources[kind] = open
}

func RegisterDestination(kind string, open OpenDestination) {
	if _, twice := destinations[kind]; twice {
		panic("two destinations called " + kind)
	}
	destinations[kind] = open
}

func openSource(ctx context.Context, kind string, s Settings) (Source, error) {
	open, ok := sources[kind]
	if !ok {
		return nil, Fatal(fmt.Errorf("this version cannot read from %q", kind))
	}
	src, err := open(ctx, s)
	if err != nil {
		return nil, err // not src: a nil pointer inside an interface is not nil
	}
	return src, nil
}

func openDestination(ctx context.Context, kind string, s Settings) (Destination, error) {
	open, ok := destinations[kind]
	if !ok {
		return nil, Fatal(fmt.Errorf("this version cannot write to %q", kind))
	}
	dest, err := open(ctx, s)
	if err != nil {
		return nil, err
	}
	return dest, nil
}

type fatal struct{ error }

func (f fatal) Unwrap() error { return f.error }

// Fatal marks an error that waiting cannot fix, such as a wrong password. It is still tried
// again, but rarely, and it raises an alert at once.
func Fatal(err error) error { return fatal{err} }

func isFatal(err error) bool { var f fatal; return errors.As(err, &f) }

type lost struct{ error }

func (l lost) Unwrap() error { return l.error }

// Lost marks an error of Read that only a new load can fix, because the source cannot go on from
// the saved position. When a person has asked for a load, the saved state is then dropped.
func Lost(err error) error { return lost{Fatal(err)} }

func isLost(err error) bool { var l lost; return errors.As(err, &l) }

type badRow struct{ error }

func (b badRow) Unwrap() error { return b.error }

// BadRow marks an Apply error that the content of the batch causes. The batch is then split
// until the bad rows are found and set aside. Use it only when the destination said so:
// for a lost connection or a full disk it would throw good rows out of the copy.
func BadRow(err error) error { return badRow{err} }

func isBadRow(err error) bool { var b badRow; return errors.As(err, &b) }

// Clock hands out positions for sources without a change log. They never go back, also not
// after a restart: store Last with the state and start from it.
type Clock struct{ Last contract.Pos }

// Next returns the position of the next poll. Number the rows of one poll in the third place.
func (c *Clock) Next() contract.Pos {
	ms := uint64(time.Now().UnixMilli())
	if ms > c.Last[0] {
		c.Last = contract.Pos{ms, 0, 0}
	} else {
		c.Last = contract.Pos{c.Last[0], c.Last[1] + 1, 0}
	}
	return c.Last
}

func marshal(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("connect: %T cannot be written as JSON: %v", v, err)) // a mistake in a connector
	}
	return raw
}
