package snowflake

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

var limits = warehouse.Limits{
	MinDate: day(1, 1, 1), MaxDate: day(9999, 12, 31),
	MinTime: day(1, 1, 1), MaxTime: day(10000, 1, 1).Add(-time.Microsecond),
	Precision: 38, Scale: 37, Text: 16 << 20, Binary: 8 << 20, RealTime: true,
}

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// column is a type at Snowflake: how it is written in CREATE TABLE, what INFORMATION_SCHEMA calls
// it, and how it is read from the text in the staged file.
type column struct {
	write, kind string
	p, s        int
	read        string // %s is the text
}

func typeOf(c connect.Column) column {
	number := func(p, s int) column {
		return column{fmt.Sprintf("NUMBER(%d,%d)", p, s), "NUMBER", p, s, fmt.Sprintf("TO_NUMBER(%%s, %d, %d)", p, s)}
	}
	switch c.Type {
	case connect.Boolean:
		return column{"BOOLEAN", "BOOLEAN", 0, 0, "TO_BOOLEAN(%s)"}
	case connect.Int:
		return number(10, 0)
	case connect.Long:
		return number(19, 0)
	case connect.Float, connect.Double:
		return column{"FLOAT", "FLOAT", 0, 0, "TO_DOUBLE(%s)"}
	case connect.Decimal:
		if p, s, ok := limits.Decimal(c); ok {
			return number(p, s)
		}
	case connect.Date:
		return column{"DATE", "DATE", 0, 0, "TO_DATE(%s, 'YYYY-MM-DD')"}
	case connect.Time:
		return column{"TIME(6)", "TIME", 0, 0, "TO_TIME(%s, 'HH24:MI:SS.FF6')"}
	case connect.Timestamp:
		return column{"TIMESTAMP_NTZ(6)", "TIMESTAMP_NTZ", 0, 0, `TO_TIMESTAMP_NTZ(%s, 'YYYY-MM-DD"T"HH24:MI:SS.FF6')`}
	case connect.Timestamptz:
		return column{"TIMESTAMP_TZ(6)", "TIMESTAMP_TZ", 0, 0, `TO_TIMESTAMP_TZ(%s, 'YYYY-MM-DD"T"HH24:MI:SS.FF6TZH:TZM')`}
	case connect.Binary:
		return column{"BINARY", "BINARY", 0, 0, "TO_BINARY(%s, 'BASE64')"}
	case connect.Struct, connect.List:
		return column{"VARIANT", "VARIANT", 0, 0, "PARSE_JSON(%s)"}
	}
	return column{"VARCHAR", "TEXT", 0, 0, "%s"}
}

// name is how a name of the source is written at Snowflake.
func (d *destination) name(s string) string {
	if d.exact {
		return s
	}
	return strings.ToUpper(s)
}

func (d *destination) schema(t *connect.Target) string {
	return quote(d.database) + "." + quote(d.name(t.Schema))
}

func (d *destination) table(t *connect.Target) string {
	return d.schema(t) + "." + quote(d.name(t.Name))
}

func (d *destination) usable(t *connect.Target) error {
	for _, n := range [][2]string{{"schema", t.Schema}, {"table", t.Name}} {
		if err := warehouse.Name(n[0], n[1], 255); err != nil {
			return err
		}
	}
	if len(t.Keys) == 0 {
		return connect.Fatal(fmt.Errorf("%s.%s has no key columns", t.Schema, t.Name))
	}
	seen := map[string]string{}
	for _, c := range t.Columns {
		if err := warehouse.Name("column", c.Name, 255); err != nil {
			return err
		}
		if other, twice := seen[d.name(c.Name)]; twice {
			return connect.Fatal(fmt.Errorf("the columns %s and %s of %s.%s get the same name in capitals; switch that setting off", other, c.Name, t.Schema, t.Name))
		}
		seen[d.name(c.Name)] = c.Name
		if k := typeOf(c).kind; slices.Contains(t.Keys, c.Name) && k == "VARIANT" {
			return connect.Fatal(fmt.Errorf("the nested column %s cannot be a key in Snowflake", c.Name))
		}
	}
	return nil
}

type stored struct {
	kind string
	p, s int
}

func (d *destination) columns(ctx context.Context, t *connect.Target) (map[string]stored, error) {
	c, err := d.session(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := c.QueryContext(ctx, "SELECT COLUMN_NAME, DATA_TYPE, NUMERIC_PRECISION, NUMERIC_SCALE FROM "+quote(d.database)+
		".INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", d.name(t.Schema), d.name(t.Name))
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	out := map[string]stored{}
	for rows.Next() {
		var name, kind string
		var p, s sql.NullInt64
		if err := rows.Scan(&name, &kind, &p, &s); err != nil {
			return nil, explain(err)
		}
		out[name] = stored{kind, int(p.Int64), int(s.Int64)}
	}
	return out, explain(rows.Err())
}

func (d *destination) Prepare(ctx context.Context, t *connect.Target) error {
	if err := d.usable(t); err != nil {
		return err
	}
	have, err := d.columns(ctx, t)
	if err != nil {
		return err
	}
	if len(have) == 0 {
		c, err := d.session(ctx)
		if err != nil {
			return err
		}
		var n int // asked first, so that a role without CREATE SCHEMA can use a schema that is there
		if err := c.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quote(d.database)+".INFORMATION_SCHEMA.SCHEMATA WHERE SCHEMA_NAME = ?", d.name(t.Schema)).Scan(&n); err != nil {
			return explain(err)
		}
		if n == 0 {
			if err := d.exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+d.schema(t)); err != nil {
				return err
			}
		}
		if err := d.exec(ctx, d.create(t)); err != nil {
			return err
		}
		if have, err = d.columns(ctx, t); err != nil {
			return err
		}
	}
	var add []string
	for _, c := range t.Columns {
		want := typeOf(c)
		got, ok := have[d.name(c.Name)]
		switch {
		case !ok:
			add = append(add, "ALTER TABLE "+d.table(t)+" ADD COLUMN IF NOT EXISTS "+quote(d.name(c.Name))+" "+want.write)
		case got.kind != want.kind || want.kind == "NUMBER" && (got.s < want.s || got.p-got.s < want.p-want.s):
			return connect.Fatal(fmt.Errorf("the column %s of %s.%s is %s in Snowflake, but its values are now %s", c.Name, t.Schema, t.Name, got, want.write))
		}
	}
	for _, statement := range add {
		if err := d.exec(ctx, statement); err != nil {
			return err
		}
	}
	return d.makeStage(ctx, t)
}

func (s stored) String() string {
	if s.kind == "NUMBER" {
		return fmt.Sprintf("NUMBER(%d,%d)", s.p, s.s)
	}
	return s.kind
}

func (d *destination) create(t *connect.Target) string {
	var cols, keys []string
	for _, c := range t.Columns {
		line := quote(d.name(c.Name)) + " " + typeOf(c).write
		if slices.Contains(t.Keys, c.Name) {
			line += " NOT NULL"
		}
		cols = append(cols, line)
	}
	for _, k := range t.Keys {
		keys = append(keys, quote(d.name(k)))
	}
	kind := "TABLE"
	if d.transient {
		kind = "TRANSIENT TABLE"
	}
	return fmt.Sprintf("CREATE %s IF NOT EXISTS %s (%s, PRIMARY KEY (%s)) DATA_RETENTION_TIME_IN_DAYS = %d",
		kind, d.table(t), strings.Join(cols, ", "), strings.Join(keys, ", "), d.retention)
}

// makeStage makes the stage of this session. Snowflake drops it with its files when the session ends.
func (d *destination) makeStage(ctx context.Context, t *connect.Target) error {
	if d.stage != "" {
		return nil
	}
	stage := d.schema(t) + "." + quote("CDC_CONNECT_STAGE")
	if err := d.exec(ctx, "CREATE TEMPORARY STAGE IF NOT EXISTS "+stage+" FILE_FORMAT = (TYPE = JSON COMPRESSION = GZIP)"); err != nil {
		return err
	}
	d.stage = stage
	return nil
}
