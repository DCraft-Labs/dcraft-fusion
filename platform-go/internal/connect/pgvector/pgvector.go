// Package pgvector keeps pieces of text with their embeddings in PostgreSQL with the pgvector extension.
package pgvector

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func init() { vectors.Register("pgvector", openStore) }

// Limits of pgvector's HNSW index: numbers of 4 bytes up to 2000 dimensions, of 2 bytes up to 4000.
const (
	mostVector  = 2000
	mostHalfvec = 4000
	mostName    = 63 // PostgreSQL cuts longer names without saying so
)

type store struct {
	pool *pgxpool.Pool
	cfg  vectors.Config
	on   *bool // whether a search can go on when rights leave too few results; set by Ready
}

func openStore(ctx context.Context, s connect.Settings, c vectors.Config) (vectors.Store, error) {
	st, err := connectStore(ctx, s, c)
	if err != nil {
		return nil, err // and not a nil *store in it
	}
	return st, nil
}

func connectStore(ctx context.Context, s connect.Settings, c vectors.Config) (*store, error) {
	if err := s.Need("host", "database", "user"); err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig("sslmode=disable") // the encryption is set below
	if err != nil {
		return nil, errors.New("the PostgreSQL settings of this computer cannot be read")
	}
	port := s.Int("port", 5432)
	if port < 1 || port > 65535 {
		return nil, connect.Fatal(errors.New("the port must be between 1 and 65535"))
	}
	if err := connect.Reachable(ctx, s.Str("host"), port); err != nil {
		return nil, err
	}
	to := cfg.ConnConfig
	to.Host, to.Port, to.Database = s.Str("host"), uint16(port), s.Str("database")
	to.User, to.Password, to.Fallbacks = s.Str("user"), "", nil
	if p, ok := s["password"].(string); ok {
		to.Password = p // not trimmed: a password may end in a space
	}
	to.ConnectTimeout = 15 * time.Second
	to.DialFunc, to.LookupFunc = connect.Dial, func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	to.RuntimeParams = map[string]string{"application_name": "dcraft-connect"}
	switch mode := s.Str("sslmode"); mode {
	case "disable":
	case "", "verify-full", "require":
		if to.TLSConfig, err = vectors.TLS(s.Str("ca_certificate"), mode != "require"); err != nil {
			return nil, err
		}
		to.TLSConfig.ServerName = to.Host
	default:
		return nil, connect.Fatal(errors.New("the encryption must be verify-full, require or disable"))
	}
	cfg.MaxConns = 2
	if c.Reading {
		cfg.MaxConns = 8
		to.RuntimeParams["application_name"] = "dcraft-search"
		to.RuntimeParams["default_transaction_read_only"] = "on"
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, explain(err)
	}
	return &store{pool: pool, cfg: c}, nil
}

func (s *store) Close() error { s.pool.Close(); return nil }

func q(names ...string) string { return pgx.Identifier(names).Sanitize() }

func full(schema, table string) string {
	if schema == "" {
		return q(table)
	}
	return q(schema, table)
}

func pieces(p *vectors.Place) string { return full(p.Schema, vectors.Short(p.Table, mostName)) }
func records(p *vectors.Place) string {
	return full(p.Schema, vectors.Short(vectors.RecordsOf(p.Table), mostName))
}

func (s *store) vectorType() string {
	if s.cfg.Dims > mostVector && s.cfg.Dims <= mostHalfvec {
		return "halfvec"
	}
	return "vector"
}

func (s *store) Check(ctx context.Context) error {
	if err := s.extension(ctx); err != nil {
		return err
	}
	var create bool
	err := s.pool.QueryRow(ctx, `SELECT has_database_privilege(current_database(), 'CREATE') OR EXISTS (
		SELECT FROM pg_namespace WHERE nspname !~ '^pg_' AND has_schema_privilege(oid, 'CREATE'))`).Scan(&create)
	if err != nil {
		return explain(err)
	}
	if !create {
		return connect.Fatal(errors.New("this user may not create tables anywhere in this database"))
	}
	return nil
}

// extension makes sure that pgvector is there and new enough.
func (s *store) extension(ctx context.Context) error {
	var version *string
	find := "SELECT (SELECT extversion FROM pg_extension WHERE extname = 'vector')"
	if err := s.pool.QueryRow(ctx, find).Scan(&version); err != nil {
		return explain(err)
	}
	if version == nil {
		if _, err := s.pool.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS vector"); err != nil && !madeMeanwhile(err) {
			return connect.Fatal(fmt.Errorf("the extension vector is not there. An administrator has to run CREATE EXTENSION vector in this database: %w", explain(err)))
		}
		if err := s.pool.QueryRow(ctx, find).Scan(&version); err != nil {
			return explain(err)
		}
	}
	if version == nil || !atLeast(*version, 0, 7) {
		return connect.Fatal(errors.New("pgvector is too old; version 0.7 or newer is needed"))
	}
	return nil
}

func atLeast(version string, major, minor int) bool {
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return false
	}
	a, _ := strconv.Atoi(parts[0])
	b, _ := strconv.Atoi(parts[1])
	return a > major || a == major && b >= minor
}

func sqlType(kind string) string {
	switch kind {
	case connect.Boolean:
		return "boolean"
	case connect.Int, connect.Long:
		return "bigint"
	case connect.Float, connect.Double:
		return "double precision"
	case connect.Decimal:
		return "numeric"
	case connect.Date:
		return "date"
	case connect.Timestamp:
		return "timestamp without time zone"
	case connect.Timestamptz:
		return "timestamp with time zone"
	case connect.Struct, connect.List:
		return "jsonb"
	}
	return "text"
}

// madeMeanwhile: another connection made the same schema or extension at the same moment. IF NOT EXISTS does not cover that.
func madeMeanwhile(err error) bool {
	var e *pgconn.PgError
	return errors.As(err, &e) && (e.Code == "42P06" || e.Code == "42710" || e.Code == "23505")
}

func (s *store) Create(ctx context.Context, p *vectors.Place) error {
	if !p.RecordsOnly {
		if err := s.extension(ctx); err != nil {
			return err
		}
	}
	if p.Schema != "" {
		var there bool
		if err := s.pool.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_namespace WHERE nspname = $1)", p.Schema).Scan(&there); err != nil {
			return explain(err)
		}
		if !there {
			_, err := s.pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+q(p.Schema))
			if err != nil && !madeMeanwhile(err) {
				return explain(err)
			}
		}
	}
	rec := records(p)
	for _, sql := range []string{
		"CREATE TABLE IF NOT EXISTS " + rec + " (id uuid PRIMARY KEY, " + q(vectors.FieldFind) + " text[] NOT NULL DEFAULT '{}', " + q(vectors.FieldBody) + " text NOT NULL)",
		"CREATE INDEX IF NOT EXISTS " + index(vectors.RecordsOf(p.Table), "find") + " ON " + rec + " USING gin (" + q(vectors.FieldFind) + ")",
	} {
		if _, err := s.pool.Exec(ctx, sql); err != nil {
			return explain(err)
		}
	}
	if p.RecordsOnly {
		return nil
	}
	return s.createPieces(ctx, p)
}

func index(table, what string) string { return q(vectors.Short(table+"_"+what+"_idx", mostName)) }

func (s *store) createPieces(ctx context.Context, p *vectors.Place) error {
	name := pieces(p)
	kind := fmt.Sprintf("%s(%d)", s.vectorType(), p.Dims)
	_, err := s.pool.Exec(ctx, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (%s uuid, %s integer, %s text NOT NULL, %s %s NOT NULL, %s text[] NOT NULL DEFAULT '{}', %s text[] NOT NULL DEFAULT '{}', PRIMARY KEY (%s, %s))",
		name, q(vectors.FieldDoc), q(vectors.FieldNo), q(vectors.FieldText), q(vectors.FieldVector), kind, q(vectors.FieldReaders), q(vectors.FieldLimited), q(vectors.FieldDoc), q(vectors.FieldNo)))
	if err != nil {
		return explain(err)
	}
	rows, err := s.pool.Query(ctx, "SELECT attname, format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped", name)
	if err != nil {
		return explain(err)
	}
	have := map[string]string{}
	var column, is string
	if _, err := pgx.ForEachRow(rows, []any{&column, &is}, func() error { have[column] = is; return nil }); err != nil {
		return explain(err)
	}
	if got := have[vectors.FieldVector]; !strings.HasSuffix(got, kind) { // the type can carry its schema
		if got == "" {
			return connect.Fatal(fmt.Errorf("the table %s exists, but this product did not make it. Choose another name", name))
		}
		return connect.Fatal(fmt.Errorf("the table %s holds %s, but the settings need %s", name, got, kind))
	}
	for _, c := range p.Columns {
		want, got := sqlType(c.Type), have[c.Name]
		switch {
		case got == "":
			if len(c.Name) > mostName {
				return connect.Fatal(fmt.Errorf("the column name %s is longer than PostgreSQL allows. Leave it out with \"columns to keep\"", c.Name))
			}
			_, err = s.pool.Exec(ctx, "ALTER TABLE "+name+" ADD COLUMN IF NOT EXISTS "+q(c.Name)+" "+want)
		case got == want:
		case want == "text":
			_, err = s.pool.Exec(ctx, "ALTER TABLE "+name+" ALTER COLUMN "+q(c.Name)+" TYPE text")
		default:
			return connect.Fatal(fmt.Errorf("the column %s of %s is %s, but the source now sends %s", c.Name, name, got, want))
		}
		if err != nil {
			return explain(err)
		}
	}
	// One index for both lists: a search asks for both, and few documents have a second condition.
	indexes := []string{"CREATE INDEX IF NOT EXISTS " + index(p.Table, "rights") + " ON " + name +
		" USING gin (" + q(vectors.FieldReaders) + ", " + q(vectors.FieldLimited) + ")"}
	indexes = append(indexes, "CREATE INDEX IF NOT EXISTS "+s.wordsName(p.Table)+" ON "+name+" USING gin ("+s.wordIndex()+")")
	if p.Dims <= mostHalfvec { // more dimensions cannot have an index; a search then reads every row
		ops := map[string]string{"cosine": "cosine_ops", "dot": "ip_ops", "l2": "l2_ops"}[p.Metric]
		indexes = append(indexes, fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s USING hnsw (%s %s_%s)",
			index(p.Table, "embedding_"+p.Metric), name, q(vectors.FieldVector), s.vectorType(), ops))
	}
	for _, c := range p.Columns {
		if slices.ContainsFunc(p.Filter, func(f string) bool { return strings.EqualFold(f, c.Name) }) {
			method := " ("
			if c.Type == connect.Struct || c.Type == connect.List {
				method = " USING gin ("
			}
			indexes = append(indexes, "CREATE INDEX IF NOT EXISTS "+index(p.Table, "by_"+c.Name)+" ON "+name+method+q(c.Name)+")")
		}
	}
	for _, sql := range indexes {
		if _, err := s.pool.Exec(ctx, sql); err != nil {
			return explain(err)
		}
	}
	return nil
}

// explain keeps values out of errors: PostgreSQL quotes them in its messages.
func explain(err error) error {
	var e *pgconn.PgError
	if !errors.As(err, &e) {
		var connecting *pgconn.ConnectError
		if errors.As(err, &connecting) {
			var no net.Error
			if errors.As(err, &no) {
				return fmt.Errorf("PostgreSQL cannot be reached: %w", no)
			}
			return errors.New("PostgreSQL cannot be reached, or the encryption could not be agreed on")
		}
		return err
	}
	at := ""
	for _, v := range []string{e.TableName, e.ColumnName, e.ConstraintName} {
		if v != "" {
			at += " " + v
		}
	}
	if e.Code == "42P01" { // no such table
		return connect.Fatal(fmt.Errorf("%w: PostgreSQL error %s: %s", vectors.ErrMissing, e.Code, e.Message))
	}
	switch e.Code[:2] {
	case "22", "23": // a value that does not fit
		return fmt.Errorf("%w: PostgreSQL error %s%s", vectors.ErrContent, e.Code, at)
	case "28", "3D", "42": // login, database, rights or names; these messages hold no values
		return connect.Fatal(fmt.Errorf("PostgreSQL error %s: %s", e.Code, e.Message))
	}
	return fmt.Errorf("PostgreSQL error %s%s", e.Code, at)
}
