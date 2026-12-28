package proof

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
)

// copySide is a table that is compared with its source.
type copySide interface {
	fields() (fieldList, error)
	named(column string) string // how a column of the source is written there
	label() string              // for people
	refresh(ctx context.Context) error
	// scan reads all rows, or those that in covers where the table can be read so. It leaves out
	// deleted rows, and those that the plan's limits of age leave out.
	scan(ctx context.Context, p *plan, in span, each func(record) error) error
	// find reads the rows with these keys, and may give others too.
	find(ctx context.Context, p *plan, keys []string, each func(record) error) error
	// position is how far the copy itself says it is, if it does.
	position(connection *string) (mark, bool)
	version() string
	note() string
	close()
}

// place says where a copy is. It holds a login: never print it.
type place struct {
	Kind          string           `json:"kind"`
	DestinationID string           `json:"destination_id"`
	Settings      connect.Settings `json:"settings"`
	Schema        string           `json:"schema"`
	Table         string           `json:"table"`
	Name          string           `json:"name"`           // of the destination, for people
	DeletedColumn string           `json:"deleted_column"` // rows with a value in it count as deleted
	LagMinutes    int              `json:"lag_minutes"`    // of another tool
}

const (
	kindLake     = "iceberg"
	kindPostgres = "postgres"
)

func openCopy(ctx context.Context, l *lake.Lake, job *contract.Job, at *place) (copySide, error) {
	if at == nil { // a control plane that knows only the lake
		t, err := l.ForJob(ctx, job)
		if err != nil {
			return nil, err
		}
		return newestState(ctx, l, *job.DestinationID, t)
	}
	switch {
	case at.Kind == kindLake:
		t, err := l.Table(ctx, at.DestinationID, at.Schema+"."+at.Table)
		if errors.Is(err, lake.ErrNoTable) {
			err = worker.Permanent(err)
		}
		if err != nil {
			return nil, err
		}
		return newestState(ctx, l, at.DestinationID, t)
	case vectors.IsStore(at.Kind):
		return openDocs(ctx, at)
	}
	var d connect.Readable
	var done func() error
	if at.Kind == kindPostgres {
		p, err := openPostgresCopy(ctx, at)
		if err != nil {
			return nil, err
		}
		d, done = p, p.Close
	} else {
		dest, err := connect.OpenAs(ctx, at.Kind, at.Settings)
		if err != nil {
			return nil, said(err)
		}
		readable, ok := dest.(connect.Readable)
		if !ok {
			_ = dest.Close()
			return nil, worker.Permanent(fmt.Errorf("tables at destinations of the type %q cannot be read back, so they cannot be compared", at.Kind))
		}
		d, done = readable, dest.Close
	}
	t, err := d.Stored(ctx, at.Schema, at.Table)
	if err == nil && t == nil {
		err = worker.Permanent(fmt.Errorf("there is no table %s.%s at the destination", at.Schema, at.Table))
	}
	if err != nil {
		_ = done()
		return nil, said(err)
	}
	c := storedCopy{d: d, t: t, done: done}
	switch r := d.(type) {
	case connect.TextReader:
		return &textCopy{c, r}, nil
	case connect.ArrowReader:
		return &arrowCopy{c, r}, nil
	}
	_ = done()
	return nil, worker.Permanent(fmt.Errorf("tables at destinations of the type %q cannot be read back, so they cannot be compared", at.Kind))
}

// said keeps an error that a person has to solve from being tried again.
func said(err error) error {
	if connect.IsFatal(err) {
		return worker.Permanent(err)
	}
	return err
}

// lakeCopy is an Iceberg table.
type lakeCopy struct {
	t       *lake.Table
	rows    *lakeRows
	history bool // t is a history table
}

// newestState is the table, or the current versions in its history when only that is kept.
func newestState(ctx context.Context, l *lake.Lake, destination string, t *lake.Table) (copySide, error) {
	name := t.HistoryInstead()
	if name == "" {
		return &lakeCopy{t: t, rows: &lakeRows{t: t}}, nil
	}
	t, err := l.Table(ctx, destination, name)
	if errors.Is(err, lake.ErrNoTable) {
		return nil, errors.New("only the history of this table is kept, and it is not written yet: compare again in some minutes")
	}
	if err != nil {
		return nil, err
	}
	return historyCopy(t), nil
}

func historyCopy(t *lake.Table) *lakeCopy {
	return &lakeCopy{t: t, rows: &lakeRows{t: t, history: true}, history: true}
}

func (c *lakeCopy) fields() (fieldList, error) {
	all, err := lakeFields(c.t.Schema())
	if c.history {
		all = slices.DeleteFunc(all, func(f field) bool { return lake.OfHistory(f.Name) })
	}
	return all, err
}

func (c *lakeCopy) named(column string) string { return column }
func (c *lakeCopy) label() string              { return "the lake" }
func (c *lakeCopy) note() string               { return "" }
func (c *lakeCopy) close()                     {}

func (c *lakeCopy) refresh(ctx context.Context) error {
	t, err := c.t.Reload(ctx)
	if err != nil {
		return err
	}
	if c.version() != versionOf(t) {
		c.rows = &lakeRows{t: t, history: c.history}
	}
	c.t = t
	return nil
}

func (c *lakeCopy) version() string { return versionOf(c.t) }

func versionOf(t *lake.Table) string {
	if s := t.CurrentSnapshot(); s != nil {
		return fmt.Sprint(s.SnapshotID)
	}
	return ""
}

func (c *lakeCopy) scan(ctx context.Context, p *plan, in span, each func(record) error) error {
	return c.rows.scan(ctx, p, in, each)
}

func (c *lakeCopy) find(ctx context.Context, p *plan, keys []string, each func(record) error) error {
	forms := p.keyForms()
	low, high := keys[0], keys[0]
	for _, k := range keys {
		if compareKeys(k, low, forms) < 0 {
			low = k
		}
		if compareKeys(k, high, forms) > 0 {
			high = k
		}
	}
	return c.rows.scan(ctx, p, span{&low, &high}, each)
}

func (c *lakeCopy) position(connection *string) (mark, bool) {
	p := c.t.Position()
	var pos contract.Pos
	epoch, err := strconv.ParseUint(p[contract.SummaryEpoch], 10, 64)
	if err != nil || connection == nil || p[contract.SummaryConnection] != *connection || !parsePos(p[contract.SummarySafePos], &pos) {
		return mark{}, false
	}
	return mark{epoch, pos}, true
}

// storedCopy is a table at a destination of the connect service, or in PostgreSQL.
type storedCopy struct {
	d    connect.Readable
	t    *connect.Stored
	done func() error
}

func (c *storedCopy) named(column string) string    { return c.d.Named(column) }
func (c *storedCopy) label() string                 { return "the copy" }
func (c *storedCopy) note() string                  { return c.t.Note }
func (c *storedCopy) refresh(context.Context) error { return nil } // every read sees the newest rows
func (c *storedCopy) position(*string) (mark, bool) { return mark{}, false }
func (c *storedCopy) version() string               { return "" }
func (c *storedCopy) close()                        { _ = c.done() }
func (c *storedCopy) column(n string) *connect.StoredColumn {
	for i := range c.t.Columns {
		if c.t.Columns[i].Name == n {
			return &c.t.Columns[i]
		}
	}
	return nil
}

// jsonText marks columns that hold nested values: they are read as JSON.
var jsonText = arrow.BinaryTypes.LargeString

var arrowTypes = map[string]arrow.DataType{
	connect.Boolean: arrow.FixedWidthTypes.Boolean, connect.Int: arrow.PrimitiveTypes.Int32, connect.Long: arrow.PrimitiveTypes.Int64,
	connect.Float: arrow.PrimitiveTypes.Float32, connect.Double: arrow.PrimitiveTypes.Float64, connect.Decimal: &arrow.Decimal128Type{Precision: 38},
	connect.Date: arrow.FixedWidthTypes.Date32, connect.Time: arrow.FixedWidthTypes.Time64us, connect.Timestamp: &arrow.TimestampType{Unit: arrow.Microsecond},
	connect.Timestamptz: arrow.FixedWidthTypes.Timestamp_us, connect.String: arrow.BinaryTypes.String, connect.Binary: arrow.BinaryTypes.Binary,
	connect.Struct: jsonText, connect.List: jsonText,
}

const native = "native" // metadata of a field: the type as the destination calls it

func (c *storedCopy) fields() (out fieldList, _ error) {
	for _, one := range c.t.Columns {
		typ := arrowTypes[one.Type]
		if typ == nil {
			typ = arrow.Null
		}
		out = append(out, field{Name: one.Name, Type: typ, Nullable: true, Metadata: arrow.NewMetadata([]string{native}, []string{one.Native})})
	}
	return out, nil
}
