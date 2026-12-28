// Package motherduck writes to MotherDuck through its PostgreSQL endpoint, so no DuckDB runs in this service.
// Every batch is one file in Amazon S3 that MotherDuck reads, and one MERGE. See the package staged.
package motherduck

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/staged"
	"dcraft/platform/internal/connect/warehouse"
)

func init() { connect.RegisterDestination("motherduck", open) }

var regions = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d$`)

func open(ctx context.Context, s connect.Settings) (connect.Destination, error) {
	if err := s.Need("region", "database", "token", "bucket"); err != nil {
		return nil, err
	}
	region := s.Str("region")
	if !regions.MatchString(region) {
		return nil, connect.Fatal(errors.New("the region must look like eu-central-1"))
	}
	if strings.HasPrefix(s.Str("database"), "md:") {
		return nil, connect.Fatal(errors.New("the database is only its name, without md:"))
	}
	// The bucket is in the same region: the residency rules check one region, and data must not take a way around it.
	files, err := staged.BucketOf(ctx, s, region)
	if err != nil {
		return nil, err
	}
	return staged.New(dialect{}, staged.Login{Host: "pg." + region + "-aws.motherduck.com", Port: 5432, Database: s.Str("database"), User: "postgres", Password: s.Str("token")}, files, nil), nil
}

type dialect struct{}

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

var limits = warehouse.Limits{
	MinDate: day(1, 1, 1), MaxDate: day(9999, 12, 31),
	MinTime: day(1, 1, 1), MaxTime: day(10000, 1, 1).Add(-time.Microsecond),
	Precision: 38, Scale: 38, RealTime: true, NoNul: true,
}

func (dialect) Name() string             { return "MotherDuck" }
func (dialect) Limits() warehouse.Limits { return limits }
func (dialect) Longest() int             { return 16 << 20 } // of a JSON object for read_json

func (dialect) Type(c connect.Column) staged.Type {
	is := func(write string) staged.Type {
		return staged.Type{Write: write, Kind: strings.ToLower(write), Read: "CAST(%s AS " + write + ")"}
	}
	switch c.Type {
	case connect.Boolean:
		return is("BOOLEAN")
	case connect.Int:
		return is("INTEGER")
	case connect.Long:
		return is("BIGINT")
	case connect.Float:
		return is("FLOAT")
	case connect.Double:
		return is("DOUBLE")
	case connect.Decimal:
		if p, s, ok := limits.Decimal(c); ok {
			t := is(fmt.Sprintf("DECIMAL(%d,%d)", p, s))
			t.Kind, t.P, t.S = "decimal", p, s
			return t
		}
	case connect.Date:
		return is("DATE")
	case connect.Time:
		return is("TIME")
	case connect.Timestamp:
		return is("TIMESTAMP")
	case connect.Timestamptz:
		return is("TIMESTAMP WITH TIME ZONE")
	case connect.Binary:
		return staged.Type{Write: "BLOB", Kind: "blob", Read: "from_base64(%s)"}
	case connect.Struct, connect.List:
		return staged.Type{Write: "JSON", Kind: "json", Read: "%s"}
	}
	return staged.Type{Write: "VARCHAR", Kind: "varchar", Read: "%s"}
}

func (dialect) Fold(name string) string        { return name } // kept as written, and found in any letter case
func (dialect) Usable(_ *connect.Target) error { return nil }

func locks(t *connect.Target) string {
	return staged.Quote(t.Schema) + "." + staged.Quote(t.Name+"__cdc_lock")
}

// Lock changes one row: MotherDuck refuses the second of two transactions that do so at the same time.
func (dialect) Lock(t *connect.Target) string { return "UPDATE " + locks(t) + " SET n = n + 1" }

func (dialect) LockTable(t *connect.Target) []string {
	return []string{"CREATE TABLE IF NOT EXISTS " + locks(t) + " AS SELECT CAST(0 AS BIGINT) AS n"}
}

// Create leaves the primary key out. MERGE does not need it, and its index would slow down every batch.
func (dialect) Create(_ *connect.Target, table, columns string) string {
	return "CREATE TABLE IF NOT EXISTS " + table + " (" + columns + ")"
}

func (dialect) AddColumn(table, column string) string {
	return "ALTER TABLE " + table + " ADD COLUMN IF NOT EXISTS " + column
}

func (dialect) Load(t *connect.Target, address string) (before []string, from string, after []string) {
	cols := []string{"d: 'VARCHAR'"}
	for i := range t.Keys {
		cols = append(cols, fmt.Sprintf("k%d: 'VARCHAR'", i))
	}
	for i, c := range t.Columns {
		kind := "VARCHAR"
		if c.Type == connect.Struct || c.Type == connect.List {
			kind = "JSON"
		}
		cols = append(cols, fmt.Sprintf("c%d: '%s'", i, kind))
	}
	return nil, "read_json(" + staged.Text(address) + ", format = 'newline_delimited', compression = 'gzip', maximum_object_size = 16777216, columns = {" + strings.Join(cols, ", ") + "})", nil
}

func (h dialect) Merge(t *connect.Target, table, from string) []string {
	var on, set, names, values []string
	for i, k := range t.Keys {
		on = append(on, fmt.Sprintf("cdc_old.%s = cdc_new.k%d", staged.Quote(k), i))
	}
	for i, c := range t.Columns {
		names, values = append(names, staged.Quote(c.Name)), append(values, fmt.Sprintf("cdc_new.c%d", i))
		if !slices.Contains(t.Keys, c.Name) {
			set = append(set, fmt.Sprintf("%s = cdc_new.c%d", staged.Quote(c.Name), i))
		}
	}
	return []string{"MERGE INTO " + table + " AS cdc_old USING (" + staged.Rows(h, t, from) + ") AS cdc_new ON " + strings.Join(on, " AND ") +
		" WHEN MATCHED AND cdc_new.gone THEN DELETE WHEN MATCHED THEN UPDATE SET " + strings.Join(set, ", ") +
		" WHEN NOT MATCHED AND NOT cdc_new.gone THEN INSERT (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")"}
}

const here = " WHERE table_catalog = current_database()"

func same(column, name string) string {
	return " AND lower(" + column + ") = lower(" + staged.Text(name) + ")"
}

func (dialect) Columns(schema, table string) string {
	return "SELECT column_name, CASE WHEN data_type LIKE 'DECIMAL(%' THEN 'decimal' ELSE lower(data_type) END, numeric_precision, numeric_scale FROM information_schema.columns" +
		here + same("table_schema", schema) + same("table_name", table) + " ORDER BY ordinal_position"
}

func (dialect) Find(schema, table string) string {
	return "SELECT table_schema, table_name FROM information_schema.tables" + here + same("table_schema", schema) + same("table_name", table) + " LIMIT 1"
}

func (dialect) HasSchema(schema string) string {
	return "SELECT count(*) FROM information_schema.schemata WHERE catalog_name = current_database()" + same("schema_name", schema)
}

func (dialect) Hash(e string) string { return "sha256(" + e + ")" }
func (dialect) Trim(e string) string {
	return "lower(trim(" + e + ", ' ' || chr(9) || chr(10) || chr(12) || chr(13)))"
}

func (dialect) Native(s staged.Stored) (string, *int, *int) {
	switch s.Kind {
	case "boolean":
		return connect.Boolean, nil, nil
	case "tinyint", "smallint", "integer", "utinyint", "usmallint":
		return connect.Int, nil, nil
	case "bigint", "uinteger":
		return connect.Long, nil, nil
	case "decimal":
		return connect.Decimal, &s.P, &s.S
	case "float":
		return connect.Float, nil, nil
	case "double":
		return connect.Double, nil, nil
	case "varchar", "uuid":
		return connect.String, nil, nil
	case "date":
		return connect.Date, nil, nil
	case "time":
		return connect.Time, nil, nil
	case "timestamp":
		return connect.Timestamp, nil, nil
	case "timestamp with time zone":
		return connect.Timestamptz, nil, nil
	case "blob":
		return connect.Binary, nil, nil
	case "json":
		return connect.Struct, nil, nil
	}
	return "", nil, nil
}

func (dialect) Text(c connect.StoredColumn) string {
	q := staged.Quote(c.Name)
	switch c.Type {
	case connect.Timestamp:
		return "strftime(" + q + ", '%Y-%m-%dT%H:%M:%S.%f')"
	case connect.Timestamptz:
		return "strftime(" + q + " AT TIME ZONE 'UTC', '%Y-%m-%dT%H:%M:%S.%f') || 'Z'"
	case connect.Binary:
		return "base64(" + q + ")"
	}
	return "CAST(" + q + " AS VARCHAR)"
}

// Batch knows the errors of DuckDB by how their text begins: https://duckdb.org/docs/stable/dev/internal_errors
func (dialect) Batch(e *pgconn.PgError) (string, bool) {
	m := strings.ToLower(e.Message)
	switch {
	case strings.Contains(m, "conflict"):
		return "another transaction changed the table in MotherDuck at the same time; the batch is written again", false
	case strings.Contains(m, "conversion error") || strings.Contains(m, "out of range error"):
		return "MotherDuck does not accept a value of the batch", true
	case strings.Contains(m, "http") || strings.Contains(m, "io error") || strings.Contains(m, "no files found"):
		return "MotherDuck cannot read the bucket. It needs a secret for it that is stored in MotherDuck", false
	}
	return "", false
}

func (dialect) Refuses(text string) bool {
	m := strings.ToLower(text)
	return strings.Contains(m, "authentication failed") || strings.Contains(m, "invalid motherduck token") || strings.Contains(m, "jwt")
}
