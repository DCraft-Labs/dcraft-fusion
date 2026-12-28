// Package redshift writes to Amazon Redshift, clusters and serverless. Every batch is one file in Amazon S3 that
// Redshift reads with COPY into a temporary table, and a DELETE and a MERGE in the same transaction. See the package staged.
package redshift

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

func init() { connect.RegisterDestination("redshift", open) }

var (
	hosts   = regexp.MustCompile(`\.([a-z]{2}(?:-[a-z]+)+-\d)\.redshift(?:-serverless)?\.amazonaws\.com(?:\.cn)?$`)
	roles   = regexp.MustCompile(`^arn:aws[a-z-]*:iam::\d{12}:role/[A-Za-z0-9+=,.@_/-]+(,arn:aws[a-z-]*:iam::\d{12}:role/[A-Za-z0-9+=,.@_/-]+)*$`)
	regions = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d$`)
)

func open(ctx context.Context, s connect.Settings) (connect.Destination, error) {
	if err := s.Need("host", "database", "username", "password", "bucket", "region"); err != nil {
		return nil, err
	}
	host, region, role := strings.ToLower(s.Str("host")), s.Str("region"), s.Str("copy_role")
	if !regions.MatchString(region) {
		return nil, connect.Fatal(errors.New("the region must look like eu-central-1"))
	}
	if m := hosts.FindStringSubmatch(host); m != nil && m[1] != region { // data would leave the region, and AWS charges for it
		return nil, connect.Fatal(fmt.Errorf("the bucket is in %s, but Redshift is in %s; both must be in the same region", region, m[1]))
	}
	if role != "" && role != "default" && !roles.MatchString(role) {
		return nil, connect.Fatal(errors.New("the role for COPY must look like arn:aws:iam::123456789012:role/name"))
	}
	port := s.Int("port", 5439)
	if port < 1 || port > 65535 {
		return nil, connect.Fatal(errors.New("the port must be between 1 and 65535"))
	}
	files, err := staged.BucketOf(ctx, s, region)
	if err != nil {
		return nil, err
	}
	password, _ := s["password"].(string) // not trimmed: a password may end in a space
	return build(staged.Login{Host: host, Port: port, Database: s.Str("database"), User: s.Str("username"), Password: password}, files, dialect{role: role, region: region}), nil
}

func build(login staged.Login, files *staged.Bucket, how staged.Dialect) *staged.Destination {
	login.Begin = []string{"SET timezone TO 'UTC'", "SET datestyle TO 'ISO'", "SET extra_float_digits TO 2"}
	var d *staged.Destination
	d = staged.New(how, login, files, func(ctx context.Context) error {
		may := ""
		if err := d.Query(ctx, "SELECT CASE WHEN has_database_privilege(current_database(), 'CREATE') AND has_database_privilege(current_database(), 'TEMP') THEN 'yes' END",
			func(v [][]byte) error { may = string(v[0]); return nil }); err != nil {
			return err
		}
		if may != "yes" {
			return connect.Fatal(errors.New("the user needs the rights CREATE and TEMP in this database"))
		}
		return nil
	})
	return d
}

type dialect struct{ role, region string }

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// Redshift stores texts of at most 65,535 bytes. Base64 needs 4 bytes for 3.
const mostText = 65535

var limits = warehouse.Limits{
	MinDate: day(1, 1, 1), MaxDate: day(9999, 12, 31),
	MinTime: day(1, 1, 1), MaxTime: day(10000, 1, 1).Add(-time.Microsecond),
	Precision: 38, Scale: 37, Text: mostText, Binary: mostText / 4 * 3, RealTime: true, NoNul: true,
}

func (dialect) Name() string             { return "Redshift" }
func (dialect) Limits() warehouse.Limits { return limits }
func (dialect) Longest() int             { return 4 << 20 } // of a JSON object for COPY

func (dialect) Type(c connect.Column) staged.Type {
	is := func(write, kind string) staged.Type {
		return staged.Type{Write: write, Kind: kind, Read: "CAST(%s AS " + write + ")"}
	}
	switch c.Type {
	case connect.Boolean: // there is no CAST from a text
		return staged.Type{Write: "BOOLEAN", Kind: "boolean", Read: "(%s = 'true')"}
	case connect.Int:
		return is("INTEGER", "integer")
	case connect.Long:
		return is("BIGINT", "bigint")
	case connect.Float:
		return is("REAL", "real")
	case connect.Double:
		return is("DOUBLE PRECISION", "double precision")
	case connect.Decimal:
		if p, s, ok := limits.Decimal(c); ok {
			t := is(fmt.Sprintf("DECIMAL(%d,%d)", p, s), "numeric")
			t.P, t.S = p, s
			return t
		}
	case connect.Date:
		return is("DATE", "date")
	case connect.Time:
		return is("TIME", "time without time zone")
	case connect.Timestamp:
		return is("TIMESTAMP", "timestamp without time zone")
	case connect.Timestamptz:
		return is("TIMESTAMPTZ", "timestamp with time zone")
	case connect.Binary:
		return staged.Type{Write: "VARBYTE", Kind: "varbyte", Read: "TO_VARBYTE(%s, 'base64')"}
	case connect.Struct, connect.List:
		return staged.Type{Write: "SUPER", Kind: "super", Read: "%s"}
	}
	return staged.Type{Write: "VARCHAR(65535)", Kind: "character varying", Read: "%s"}
}

// Fold makes ASCII letters small, as Redshift does also with names in quotes.
func (dialect) Fold(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, name)
}

// System columns: https://docs.aws.amazon.com/redshift/latest/dg/c_unsupported-postgresql-features.html
var taken = []string{"oid", "tableoid", "xmin", "cmin", "xmax", "cmax", "ctid"}

func (h dialect) Usable(t *connect.Target) error {
	for _, c := range t.Columns {
		if slices.Contains(taken, h.Fold(c.Name)) {
			return connect.Fatal(fmt.Errorf("Redshift keeps the name %s for itself; leave this column of %s.%s out or rename it", c.Name, t.Schema, t.Name))
		}
	}
	return nil
}

func (h dialect) locks(t *connect.Target) string {
	return staged.Quote(h.Fold(t.Schema)) + "." + staged.Quote(h.Fold(t.Name)+"__cdc_lock")
}

// Lock is on a table of our own, because a lock on the table itself would also stop everybody who reads it. It
// comes before every statement that fixes what the transaction sees.
func (h dialect) Lock(t *connect.Target) string { return "LOCK TABLE " + h.locks(t) }

func (h dialect) LockTable(t *connect.Target) []string {
	return []string{"CREATE TABLE IF NOT EXISTS " + h.locks(t) + " (unused SMALLINT)"}
}

func (h dialect) Create(t *connect.Target, table, columns string) string {
	keys := make([]string, len(t.Keys))
	for i, k := range t.Keys {
		keys[i] = staged.Name(h, k)
	}
	return "CREATE TABLE IF NOT EXISTS " + table + " (" + columns + ", PRIMARY KEY (" + strings.Join(keys, ", ") + "))" // not enforced, but the planner uses it
}

func (dialect) AddColumn(table, column string) string {
	return "ALTER TABLE " + table + " ADD COLUMN " + column
}

const waiting = "cdc_connect_batch"

// Load makes the temporary table in the transaction, so that nothing is left of it when the batch fails.
func (h dialect) Load(t *connect.Target, address string) (before []string, from string, after []string) {
	return []string{h.waiting(t), h.copy(address)}, waiting, []string{"DROP TABLE " + waiting}
}

func (h dialect) waiting(t *connect.Target) string {
	cols := []string{"d VARCHAR(4)"}
	for i := range t.Keys {
		cols = append(cols, fmt.Sprintf("k%d VARCHAR(65535)", i))
	}
	for i, c := range t.Columns {
		kind := "VARCHAR(65535)"
		if c.Type == connect.Struct || c.Type == connect.List {
			kind = "SUPER"
		}
		cols = append(cols, fmt.Sprintf("c%d %s", i, kind))
	}
	return "CREATE TEMP TABLE " + waiting + " (" + strings.Join(cols, ", ") + ")"
}

func (h dialect) copy(address string) string {
	role := "default"
	if h.role != "" && h.role != "default" {
		role = "'" + h.role + "'"
	}
	return "COPY " + waiting + " FROM '" + address + "' IAM_ROLE " + role + " REGION '" + h.region + "' FORMAT AS JSON 'auto' GZIP COMPUPDATE OFF STATUPDATE OFF"
}

// Merge deletes first: MERGE of Redshift knows no condition for a row that is there.
func (h dialect) Merge(t *connect.Target, table, from string) []string {
	own := staged.Quote(h.Fold(t.Name))
	var gone, on, set, names, values []string
	for i, k := range t.Keys {
		c := t.Columns[slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == k })]
		gone = append(gone, own+"."+staged.Name(h, k)+" = "+fmt.Sprintf(h.Type(c).Read, fmt.Sprintf("%s.k%d", from, i)))
		on = append(on, fmt.Sprintf("%s.%s = cdc_new.k%d", own, staged.Name(h, k), i))
	}
	for i, c := range t.Columns {
		names, values = append(names, staged.Name(h, c.Name)), append(values, fmt.Sprintf("cdc_new.c%d", i))
		if !slices.Contains(t.Keys, c.Name) {
			set = append(set, fmt.Sprintf("%s = cdc_new.c%d", staged.Name(h, c.Name), i))
		}
	}
	return []string{
		"DELETE FROM " + table + " USING " + from + " WHERE " + from + ".d IS NOT NULL AND " + strings.Join(gone, " AND "),
		"MERGE INTO " + table + " USING (" + staged.Rows(h, t, from) + " WHERE d IS NULL) AS cdc_new ON " + strings.Join(on, " AND ") +
			" WHEN MATCHED THEN UPDATE SET " + strings.Join(set, ", ") +
			" WHEN NOT MATCHED THEN INSERT (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")",
	}
}

func (dialect) Columns(schema, table string) string {
	return "SELECT column_name, CASE lower(data_type) WHEN 'binary varying' THEN 'varbyte' WHEN 'varbinary' THEN 'varbyte' ELSE lower(data_type) END," +
		" numeric_precision, numeric_scale FROM svv_columns WHERE table_schema = " + staged.Text(schema) + " AND table_name = " + staged.Text(table) + " ORDER BY ordinal_position"
}

func (h dialect) Find(schema, table string) string {
	schema, table = strings.ReplaceAll(schema, `\`, ""), strings.ReplaceAll(table, `\`, "")
	return "SELECT DISTINCT table_schema, table_name, CASE WHEN table_schema = " + staged.Text(h.Fold(schema)) + " AND table_name = " + staged.Text(h.Fold(table)) + " THEN 0 ELSE 1 END AS n" +
		" FROM svv_columns WHERE lower(table_schema) = lower(" + staged.Text(schema) + ") AND lower(table_name) = lower(" + staged.Text(table) + ") ORDER BY n LIMIT 1"
}

func (dialect) HasSchema(schema string) string {
	return "SELECT count(*) FROM pg_namespace WHERE nspname = " + staged.Text(schema)
}

func (dialect) Hash(e string) string { return "SHA2(" + e + ", 256)" }
func (dialect) Trim(e string) string {
	return "LOWER(BTRIM(" + e + ", ' ' || CHR(9) || CHR(10) || CHR(12) || CHR(13)))"
}

func (dialect) Native(s staged.Stored) (string, *int, *int) {
	switch s.Kind {
	case "boolean":
		return connect.Boolean, nil, nil
	case "smallint", "integer":
		return connect.Int, nil, nil
	case "bigint":
		return connect.Long, nil, nil
	case "numeric":
		return connect.Decimal, &s.P, &s.S
	case "real":
		return connect.Float, nil, nil
	case "double precision":
		return connect.Double, nil, nil
	case "character varying", "character", "text":
		return connect.String, nil, nil
	case "date":
		return connect.Date, nil, nil
	case "time without time zone":
		return connect.Time, nil, nil
	case "timestamp without time zone":
		return connect.Timestamp, nil, nil
	case "timestamp with time zone":
		return connect.Timestamptz, nil, nil
	case "varbyte":
		return connect.Binary, nil, nil
	case "super":
		return connect.Struct, nil, nil
	}
	return "", nil, nil
}

func (dialect) Text(c connect.StoredColumn) string {
	q := staged.Quote(c.Name)
	switch c.Type {
	case connect.Boolean:
		return "CASE WHEN " + q + " THEN 'true' WHEN NOT " + q + " THEN 'false' END"
	case connect.Date:
		return "TO_CHAR(" + q + ", 'YYYY-MM-DD')"
	case connect.Timestamp:
		return "TO_CHAR(" + q + `, 'YYYY-MM-DD"T"HH24:MI:SS.US')`
	case connect.Timestamptz:
		return "TO_CHAR(" + q + ` AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US') || 'Z'`
	case connect.Binary:
		return "REPLACE(FROM_VARBYTE(" + q + ", 'base64'), CHR(10), '')"
	case connect.Struct, connect.List: // JSON_SERIALIZE makes the text null of NULL
		return "CASE WHEN " + q + " IS NOT NULL THEN JSON_SERIALIZE(" + q + ") END"
	case connect.String:
		return q
	}
	return "CAST(" + q + " AS VARCHAR)"
}

// Batch explains the errors of COPY, which have no code of their own.
func (dialect) Batch(e *pgconn.PgError) (string, bool) {
	m := strings.ToLower(e.Message)
	switch {
	case strings.Contains(m, "stl_load_errors") || strings.Contains(m, "sys_load_error_detail"):
		return "Redshift does not accept a value of the batch; its view SYS_LOAD_ERROR_DETAIL says more", true
	case strings.Contains(m, "s3serviceexception") || strings.Contains(m, "not authorized to assume") || strings.Contains(m, "not authorized to get credentials"):
		return "Redshift cannot read the bucket. The role for COPY must be attached to it and may list the bucket and read its objects", false
	case e.Code == "42501":
		return "the Redshift user may not write this table", false
	}
	return "", false
}

func (dialect) Refuses(text string) bool {
	return strings.Contains(text, "password authentication failed")
}
