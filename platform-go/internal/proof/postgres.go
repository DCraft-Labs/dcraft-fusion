package proof

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/worker"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type postgresSource struct {
	conn         *pgx.Conn
	at           *address
	schema, name string
}

// postgresConfig is how the workers of this product log in to PostgreSQL.
func (a *address) postgresConfig() (*pgx.ConnConfig, error) {
	tlsc, err := a.tlsConfig()
	if err != nil {
		return nil, err
	}
	mode := "prefer"
	if tlsc != nil || setting(a.SSLConfig, "ssl_mode") == "disable" {
		mode = "disable" // or replaced below
	}
	u := url.URL{Scheme: "postgres", User: url.UserPassword(a.Username, a.Password), Path: "/" + a.Database,
		Host: net.JoinHostPort(a.Host, strconv.Itoa(a.Port)), RawQuery: "sslmode=" + mode}
	c, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, worker.Permanent(errors.New("the connection settings cannot be used"))
	}
	if tlsc != nil {
		c.TLSConfig, c.Fallbacks = tlsc, nil
	}
	c.ConnectTimeout = connectTime
	// Not into this installation: see connect.Dial, which also looks the name up.
	c.DialFunc, c.LookupFunc = connect.Dial, func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	c.RuntimeParams["application_name"] = appName
	return c, nil
}

// PostgresConfig is the same for a destination. The error never holds the password.
func PostgresConfig(host string, port int, database, username, password string, ssl bool, sslConfig map[string]any) (*pgx.ConnConfig, error) {
	a := address{Host: host, Port: port, Database: database, Username: username, Password: password, SSL: ssl, SSLConfig: sslConfig}
	return a.postgresConfig()
}

func openPostgres(ctx context.Context, t *task) (dialect, error) {
	a := &t.Source
	c, err := a.postgresConfig()
	if err != nil {
		return nil, err
	}
	c.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol // answers come as text
	p := &postgresSource{at: a, schema: t.SourceSchema, name: t.SourceTable}
	if p.schema == "" {
		p.schema = "public"
	}
	if p.conn, err = pgx.ConnectConfig(ctx, c); err != nil {
		return nil, fmt.Errorf("connect to the source: %w", a.clean(err))
	}
	_, err = p.conn.Exec(ctx, fmt.Sprintf(`SET default_transaction_read_only = on; SET statement_timeout = %d;
SET lock_timeout = 2000; SET TimeZone = 'UTC'; SET DateStyle = 'ISO, YMD'; SET extra_float_digits = 3; SET bytea_output = 'hex'`,
		statementTime.Milliseconds()))
	if err != nil {
		p.close()
		return nil, fmt.Errorf("prepare the source session: %w", p.explain(err))
	}
	return p, nil
}

func (p *postgresSource) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.conn.Close(ctx)
}

func (p *postgresSource) query(ctx context.Context, q string, args []any, each func([][]byte) error) error {
	rows, err := p.conn.Query(ctx, q, args...)
	if err != nil {
		return p.explain(err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows.RawValues()); err != nil {
			return err
		}
	}
	return p.explain(rows.Err())
}

// explain drops texts that may quote a row's values.
func (p *postgresSource) explain(err error) error {
	var e *pgconn.PgError
	if !errors.As(err, &e) {
		return p.at.clean(err)
	}
	switch {
	case e.Code == "57014": // statement_timeout
		return errSlow
	case e.Code == "42501", strings.HasPrefix(e.Code, "28"): // no permission
		return worker.Permanent(p.at.clean(err))
	case strings.HasPrefix(e.Code, "42"), strings.HasPrefix(e.Code, "08"), strings.HasPrefix(e.Code, "53"), strings.HasPrefix(e.Code, "57"):
		return p.at.clean(err)
	}
	return fmt.Errorf("the source refused a query with SQLSTATE %s", e.Code)
}

func (p *postgresSource) columns(ctx context.Context) (out []sourceColumn, err error) {
	err = p.query(ctx, `SELECT a.attname, COALESCE(b.typname, t.typname), COALESCE(b.typcategory, t.typcategory)
FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid LEFT JOIN pg_type b ON t.typtype = 'd' AND b.oid = t.typbasetype
WHERE a.attrelid = to_regclass($1) AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`,
		[]any{p.table()}, func(r [][]byte) error {
			c := sourceColumn{name: string(r[0]), typeName: string(r[1]), kind: postgresKind(string(r[1]))}
			if cat := string(r[2]); cat == "A" || cat == "C" { // arrays and composite types travel as JSON
				c.kind = kJSON
			}
			out = append(out, c)
			return nil
		})
	return out, err
}

func postgresKind(typ string) kind {
	switch typ {
	case "int2", "int4", "int8", "oid":
		return kWhole
	case "numeric":
		return kDecimal
	case "float4":
		return kReal32
	case "float8":
		return kReal64
	case "bool":
		return kBool
	case "date":
		return kDate
	case "timestamp":
		return kMoment
	case "timestamptz":
		return kMomentZone
	case "time":
		return kClock
	case "bytea":
		return kBytes
	case "uuid":
		return kUUID
	case "json", "jsonb":
		return kJSON
	}
	return kText
}

func (p *postgresSource) uniqueKeys(ctx context.Context) (out [][]string, err error) {
	usable, last := []bool{}, ""
	err = p.query(ctx, `SELECT i.indexrelid::text, a.attname, a.attnotnull
FROM pg_index i CROSS JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
WHERE i.indrelid = to_regclass($1) AND i.indisunique AND i.indisvalid AND i.indpred IS NULL AND i.indexprs IS NULL
  AND k.ord <= COALESCE((to_jsonb(i) ->> 'indnkeyatts')::int, i.indnatts)
ORDER BY i.indisprimary DESC, i.indexrelid, k.ord`, []any{p.table()}, func(r [][]byte) error {
		if len(out) == 0 || string(r[0]) != last {
			out, usable, last = append(out, nil), append(usable, true), string(r[0])
		}
		i := len(out) - 1
		if string(r[2]) != "t" {
			usable[i] = false
		}
		out[i] = append(out[i], string(r[1]))
		return nil
	})
	kept := out[:0]
	for i, index := range out {
		if usable[i] {
			kept = append(kept, index)
		}
	}
	return kept, err
}

func (p *postgresSource) table() string         { return p.quote(p.schema) + "." + p.quote(p.name) }
func (p *postgresSource) quote(n string) string { return pgx.Identifier{n}.Sanitize() }
func (p *postgresSource) rowCompare() bool      { return true }

func (p *postgresSource) selected(c sourceColumn) string {
	if c.kind == kJSON && c.typeName != "json" && c.typeName != "jsonb" {
		return "to_json(" + p.quote(c.name) + ")"
	}
	return p.quote(c.name)
}

func (p *postgresSource) text(k kind, raw []byte) string {
	if k == kBytes {
		if b, err := hex.DecodeString(strings.TrimPrefix(string(raw), `\x`)); err == nil {
			return base64.StdEncoding.EncodeToString(b)
		}
	}
	return string(raw)
}

func (p *postgresSource) holder(n int, _ sourceColumn) string { return "$" + strconv.Itoa(n) }

// arg is always text: PostgreSQL reads a quoted value as the column's own type.
func (p *postgresSource) arg(c sourceColumn, text string) any {
	switch c.kind {
	case kBytes:
		return `\x` + hex.EncodeToString([]byte(text))
	case kMomentZone:
		if _, ok := parseMoment(text); ok {
			return text + "+00"
		}
	}
	return text
}

func (p *postgresSource) keyProblem(c sourceColumn) string {
	if c.kind == kJSON {
		return "its type is " + c.typeName
	}
	return ""
}

// position is the end of the write-ahead log, or how far a standby has replayed it.
func (p *postgresSource) position(ctx context.Context) (pos contract.Pos, err error) {
	ctx, cancel := context.WithTimeout(ctx, statementTime)
	defer cancel()
	err = p.query(ctx, `SELECT (CASE WHEN pg_is_in_recovery() THEN pg_last_wal_replay_lsn() ELSE pg_current_wal_insert_lsn() END
  - '0/0'::pg_lsn)::text`, nil, func(r [][]byte) error {
		n, err := strconv.ParseUint(string(r[0]), 10, 64)
		pos[0] = n
		return err
	})
	if err == nil && pos[0] == 0 {
		err = errors.New("the source does not say where its log ends")
	}
	return pos, err
}
