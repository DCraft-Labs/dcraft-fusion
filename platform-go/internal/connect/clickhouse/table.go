package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

const (
	version = "_cdc_version"
	deleted = "_cdc_deleted"
	ours    = "Kept by the connect service. Read it through the view of the same name without __versions."
)

// limits: Date32 and DateTime64(6) are limited by what every supported version can store.
var limits = warehouse.Limits{
	MinDate: day(1900, 1, 1), MaxDate: day(2299, 12, 31),
	MinTime: day(1900, 1, 1), MaxTime: day(2300, 1, 1).Add(-time.Microsecond),
	Precision: 76, Scale: 76,
}

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func quote(name string) string {
	return "`" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(name) + "`"
}

func view(t *connect.Target) string  { return quote(t.Schema) + "." + quote(t.Name) }
func store(t *connect.Target) string { return quote(t.Schema) + "." + quote(t.Name+"__versions") }

// typeOf is the type of a column. Nested values and times of day are kept as text.
func typeOf(c connect.Column, key bool) string {
	kind := "String"
	switch c.Type {
	case connect.Boolean:
		kind = "Bool"
	case connect.Int:
		kind = "Int32"
	case connect.Long:
		kind = "Int64"
	case connect.Float:
		kind = "Float32"
	case connect.Double:
		kind = "Float64"
	case connect.Decimal:
		if p, s, ok := limits.Decimal(c); ok {
			kind = fmt.Sprintf("Decimal(%d, %d)", p, s)
		}
	case connect.Date:
		kind = "Date32"
	case connect.Timestamp, connect.Timestamptz:
		kind = "DateTime64(6, 'UTC')"
	}
	if key {
		return kind
	}
	return "Nullable(" + kind + ")"
}

type stored struct {
	engine, full, order, comment string
	columns                      map[string]string // name to type
	names                        []string
}

// look reads what exists under a name, or nil.
func (d *destination) look(ctx context.Context, schema, name string) (*stored, error) {
	ctx = ch.Context(ctx, ch.WithParameters(ch.Parameters{"db": schema, "tb": name}))
	s := &stored{columns: map[string]string{}}
	err := d.db.QueryRow(ctx, "SELECT engine, engine_full, sorting_key, comment FROM system.tables WHERE database = {db:String} AND name = {tb:String}").
		Scan(&s.engine, &s.full, &s.order, &s.comment)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, explain(err)
	}
	rows, err := d.db.Query(ctx, "SELECT name, type FROM system.columns WHERE database = {db:String} AND table = {tb:String} ORDER BY position")
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	for rows.Next() {
		var n, t string
		if err := rows.Scan(&n, &t); err != nil {
			return nil, explain(err)
		}
		s.columns[n], s.names = t, append(s.names, n)
	}
	return s, explain(rows.Err())
}

func (d *destination) Prepare(ctx context.Context, t *connect.Target) error {
	if err := usable(t); err != nil {
		return err
	}
	engine, settings, err := d.database(ctx, t.Schema)
	if err != nil {
		return err
	}
	have, err := d.look(ctx, t.Schema, t.Name+"__versions")
	if err != nil {
		return err
	}
	if have == nil {
		if err := explain(d.db.Exec(ctx, createTable(t, engine, settings))); err != nil {
			return err
		}
		if have, err = d.look(ctx, t.Schema, t.Name+"__versions"); err != nil {
			return err
		}
		if have == nil {
			return errors.New("the new ClickHouse table is not visible yet")
		}
	}
	// The table is checked also after creating it, as somebody else may have been faster.
	if have.comment != ours || !strings.Contains(have.engine, "ReplacingMergeTree") {
		return connect.Fatal(fmt.Errorf("the table %s.%s__versions was not made by this service", t.Schema, t.Name))
	}
	var add []string
	for _, c := range t.Columns {
		want := typeOf(c, slices.Contains(t.Keys, c.Name))
		switch got, ok := have.columns[c.Name]; {
		case !ok:
			add = append(add, "ADD COLUMN IF NOT EXISTS "+quote(c.Name)+" "+want)
		case got != want:
			return connect.Fatal(fmt.Errorf("the column %s of %s.%s is %s in ClickHouse, but its values are now %s", c.Name, t.Schema, t.Name, got, want))
		}
	}
	for name, kind := range have.columns {
		if name != version && name != deleted && !strings.HasPrefix(kind, "Nullable(") && !slices.Contains(t.Keys, name) {
			return connect.Fatal(fmt.Errorf("%s was a key column of %s.%s, but is not any more; start with a new table", name, t.Schema, t.Name))
		}
	}
	if len(add) > 0 {
		if err := explain(d.db.Exec(ctx, "ALTER TABLE "+store(t)+" "+strings.Join(add, ", "))); err != nil {
			return err
		}
		if have, err = d.look(ctx, t.Schema, t.Name+"__versions"); err != nil {
			return err
		}
	}
	if err := d.show(ctx, t, have); err != nil {
		return err
	}
	return d.seed(ctx, t)
}

func usable(t *connect.Target) error {
	for kind, name := range map[string]string{"database": t.Schema, "table": t.Name + "__versions"} {
		if err := warehouse.Name(kind, name, 200); err != nil {
			return err
		}
	}
	if strings.ContainsAny(t.Schema+t.Name, "()") { // the driver cannot read them in a statement
		return connect.Fatal(fmt.Errorf("the name %s.%s has parentheses, which cannot be used here", t.Schema, t.Name))
	}
	for _, c := range t.Columns {
		if err := warehouse.Name("column", c.Name, 200); err != nil {
			return err
		}
		if c.Name == version || c.Name == deleted {
			return connect.Fatal(fmt.Errorf("the column name %s is needed by this service", c.Name))
		}
	}
	if len(t.Keys) == 0 {
		return connect.Fatal(fmt.Errorf("%s.%s has no key columns", t.Schema, t.Name))
	}
	return nil
}

// database makes the database if needed and gives the end of CREATE TABLE that belongs to it.
func (d *destination) database(ctx context.Context, name string) (engine, settings string, err error) {
	params := ch.Context(ctx, ch.WithParameters(ch.Parameters{"db": name}))
	err = d.db.QueryRow(params, "SELECT engine FROM system.databases WHERE name = {db:String}").Scan(&engine)
	if errors.Is(err, sql.ErrNoRows) {
		if err = d.db.Exec(ctx, "CREATE DATABASE IF NOT EXISTS "+quote(name)); err == nil {
			err = d.db.QueryRow(params, "SELECT engine FROM system.databases WHERE name = {db:String}").Scan(&engine)
		}
	}
	if err != nil {
		return "", "", explain(err)
	}
	var cloud string
	if err := d.db.QueryRow(ctx, "SELECT value FROM system.settings WHERE name = 'cloud_mode'").Scan(&cloud); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", explain(err)
	}
	// A batch counts as stored only when it is on the disk. ClickHouse Cloud stores in object storage
	// and makes every table a shared one itself.
	settings = " SETTINGS fsync_after_insert = 1, fsync_part_directory = 1"
	if engine = map[bool]string{true: "Replicated"}[engine == "Replicated"]; cloud == "1" || cloud == "true" {
		engine, settings = "", ""
	}
	return engine + "ReplacingMergeTree(" + quote(version) + ", " + quote(deleted) + ")", settings, nil
}

func createTable(t *connect.Target, engine, settings string) string {
	var cols, keys []string
	for _, c := range t.Columns {
		cols = append(cols, quote(c.Name)+" "+typeOf(c, slices.Contains(t.Keys, c.Name)))
	}
	for _, k := range t.Keys {
		keys = append(keys, quote(k))
	}
	cols = append(cols, quote(version)+" UInt64", quote(deleted)+" UInt8")
	return "CREATE TABLE IF NOT EXISTS " + store(t) + " (" + strings.Join(cols, ", ") + ") ENGINE = " + engine + " ORDER BY (" + strings.Join(keys, ", ") + ")" +
		settings + " COMMENT '" + ours + "'"
}

// show makes the view, or makes it again when columns were added.
func (d *destination) show(ctx context.Context, t *connect.Target, table *stored) error {
	have, err := d.look(ctx, t.Schema, t.Name)
	if err != nil {
		return err
	}
	if have != nil && (have.engine != "View" || have.comment != ours) {
		return connect.Fatal(fmt.Errorf("%s.%s exists in ClickHouse and was not made by this service", t.Schema, t.Name))
	}
	var names, quoted []string
	for _, n := range table.names {
		if n != version && n != deleted {
			names, quoted = append(names, n), append(quoted, quote(n))
		}
	}
	if have != nil && slices.Equal(have.names, names) {
		return nil
	}
	return explain(d.db.Exec(ctx, "CREATE OR REPLACE VIEW "+view(t)+" AS SELECT "+strings.Join(quoted, ", ")+
		" FROM "+store(t)+" FINAL WHERE "+quote(deleted)+" = 0 COMMENT '"+ours+"'"))
}

// seed makes sure that new versions are higher than the stored ones.
func (d *destination) seed(ctx context.Context, t *connect.Target) error {
	if d.seeded[store(t)] {
		return nil
	}
	var highest uint64
	if err := d.db.QueryRow(ctx, "SELECT max("+quote(version)+") FROM "+store(t)).Scan(&highest); err != nil {
		return explain(err)
	}
	d.versions.After(int64(highest))
	d.seeded[store(t)] = true
	return nil
}
