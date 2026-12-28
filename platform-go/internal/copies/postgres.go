package copies

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/proof"
	"dcraft/platform/internal/worker"
)

// postgres erases from the tables that transform-worker/postgres_events.py writes. That writer is
// another process, so connect.Alone does not stop it: both take the same lock in the database.
type postgres struct {
	conn  *pgx.Conn
	locks []string // the connections that write here
	notes []string
}

func openPostgres(ctx context.Context, p *place) (copyOf, error) {
	s := p.Settings
	if tunnel, _ := s["ssh_config"].(map[string]any); len(tunnel) > 0 {
		return nil, worker.Permanent(errors.New("a PostgreSQL destination behind an SSH tunnel cannot be reached for an erasure"))
	}
	port := 5432
	if text := fmt.Sprint(s["port"]); s["port"] != nil && text != "" {
		n, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, worker.Permanent(errors.New("the port of the destination is not a number"))
		}
		port = int(n)
	}
	first := func(names ...string) string {
		for _, n := range names {
			if v, _ := s[n].(string); v != "" {
				return v
			}
		}
		return ""
	}
	ssl, _ := s["ssl_enabled"].(bool)
	sslConfig, _ := s["ssl_config"].(map[string]any)
	cfg, err := proof.PostgresConfig(first("host"), port, first("database_name", "database", "dbname"), first("username", "user"), first("password"), ssl, sslConfig)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to the destination: %w", explain(err))
	}
	locks := slices.Sorted(slices.Values(p.Connections)) // the same order for everybody
	return &postgres{conn: conn, locks: slices.Compact(locks)}, nil
}

func (p *postgres) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return p.conn.Close(ctx)
}

func (p *postgres) Notes() []string { return p.notes }

type pgColumn struct {
	table, name, sql string // quoted
	typ              string
}

// find looks the column up as the database has it. nil: there is no such table.
func (p *postgres) find(ctx context.Context, tx pgx.Tx, t *connect.Target, column string) (*pgColumn, error) {
	table := pgx.Identifier{t.Schema, t.Name}.Sanitize()
	var there bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&there); err != nil {
		return nil, explain(err)
	}
	if !there {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT a.attname, format_type(coalesce(nullif(t.typbasetype, 0), a.atttypid), NULL) FROM pg_attribute a
JOIN pg_type t ON t.oid = a.atttypid WHERE a.attrelid = to_regclass($1) AND a.attnum > 0 AND NOT a.attisdropped`, table)
	if err != nil {
		return nil, explain(err)
	}
	c := &pgColumn{table: table}
	var name, typ string
	_, err = pgx.ForEachRow(rows, []any{&name, &typ}, func() error {
		if name == column || c.name == "" && same(name, column) {
			c.name, c.typ, c.sql = name, typ, pgx.Identifier{name}.Sanitize()
		}
		return nil
	})
	if err != nil {
		return nil, explain(err)
	}
	if c.name == "" {
		return nil, worker.Permanent(fmt.Errorf("the table in PostgreSQL has no column %q", column))
	}
	if c.typ == "json" || c.typ == "jsonb" || strings.HasSuffix(c.typ, "[]") {
		return nil, worker.Permanent(fmt.Errorf("the column %q is a list or nested, so rows cannot be matched by it", c.name))
	}
	return c, nil
}

// texts are the ways a stored value, read as text, names a person.
func (c *pgColumn) texts(stored string) []string {
	switch c.typ {
	case "bytea":
		if raw, err := hex.DecodeString(strings.TrimPrefix(stored, `\x`)); err == nil {
			return connect.PersonTexts(connect.Binary, raw)
		}
	case "numeric", "real", "double precision":
		return connect.PersonTexts(connect.Decimal, stored)
	}
	return connect.PersonTexts(connect.String, stored)
}

func (p *postgres) begin(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.conn.BeginTx(ctx, options)
	if err != nil {
		return nil, explain(err)
	}
	for _, id := range p.locks {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "dcraft:"+id); err != nil {
			_ = tx.Rollback(ctx)
			return nil, explain(err)
		}
	}
	if _, err := tx.Exec(ctx, "SET LOCAL bytea_output = 'hex'; SET LOCAL row_security = off", pgx.QueryExecModeSimpleProtocol); err != nil {
		_ = tx.Rollback(ctx)
		return nil, explain(err)
	}
	return tx, nil
}

// spellings reads every different value and keeps those that name the person. PostgreSQL's own
// lower() depends on the language settings of the database, ours does not.
func (p *postgres) spellings(ctx context.Context, tx pgx.Tx, c *pgColumn, each func(stored string, texts []string)) error {
	rows, err := tx.Query(ctx, "SELECT DISTINCT "+c.sql+"::text FROM "+c.table+" WHERE "+c.sql+" IS NOT NULL")
	if err != nil {
		return explain(err)
	}
	var v string
	_, err = pgx.ForEachRow(rows, []any{&v}, func() error { each(v, c.texts(v)); return nil })
	return explain(err)
}

func (p *postgres) Erase(ctx context.Context, t *connect.Target, column string, values []string) (int64, error) {
	tx, err := p.begin(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // nothing to undo after the commit
	c, err := p.find(ctx, tx, t, column)
	if err != nil {
		return 0, err
	}
	if c == nil {
		p.notes = append(p.notes, "the table does not exist in the destination")
		return 0, nil
	}
	var stored []string
	err = p.spellings(ctx, tx, c, func(v string, texts []string) {
		if slices.ContainsFunc(texts, func(text string) bool { return slices.Contains(values, text) }) {
			stored = append(stored, v)
		}
	})
	if err != nil {
		return 0, err
	}
	if err := p.reloading(ctx, tx, t, column, values); err != nil {
		return 0, err
	}
	var gone int64
	if len(stored) > 0 {
		done, err := tx.Exec(ctx, "DELETE FROM "+c.table+" WHERE "+c.sql+"::text = ANY($1)", stored)
		if err != nil {
			return 0, explain(err)
		}
		gone = done.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, explain(err)
	}
	// Deleted rows stay in the table's files until a vacuum. Only the owner of the table may run one.
	if _, err := p.conn.Exec(ctx, "VACUUM "+c.table, pgx.QueryExecModeSimpleProtocol); err != nil {
		if ctx.Err() != nil {
			return gone, ctx.Err()
		}
		p.notes = append(p.notes, "the clean-up of the table's files (VACUUM) was refused, so deleted rows stay in them until PostgreSQL cleans up by itself")
	}
	return gone, nil
}

// reloading removes the person from the side table that a running reload keeps the written keys in.
// It has only the key columns, so the person is there only when they are part of the key.
func (p *postgres) reloading(ctx context.Context, tx pgx.Tx, t *connect.Target, column string, values []string) error {
	if !slices.ContainsFunc(t.Keys, func(k string) bool { return same(k, column) }) {
		return nil
	}
	c, err := p.find(ctx, tx, &connect.Target{Schema: t.Schema, Name: sideTable(t.Name)}, column)
	if err != nil || c == nil {
		return err
	}
	var stored []string
	err = p.spellings(ctx, tx, c, func(v string, texts []string) {
		if slices.ContainsFunc(texts, func(text string) bool { return slices.Contains(values, text) }) {
			stored = append(stored, v)
		}
	})
	if err == nil && len(stored) > 0 {
		_, err = tx.Exec(ctx, "DELETE FROM "+c.table+" WHERE "+c.sql+"::text = ANY($1)", stored)
	}
	return explain(err)
}

func (p *postgres) Values(ctx context.Context, t *connect.Target, column string, each func(value string) error) error {
	tx, err := p.begin(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // it only reads
	c, err := p.find(ctx, tx, t, column)
	if err != nil || c == nil {
		return err
	}
	var failed error
	err = p.spellings(ctx, tx, c, func(_ string, texts []string) {
		for _, text := range texts {
			if failed == nil {
				failed = each(text)
			}
		}
	})
	return errors.Join(err, failed)
}

// explain drops everything that may quote a value or the login.
func explain(err error) error {
	var refused *pgconn.PgError
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if !errors.As(err, &refused) {
		var network net.Error
		if errors.As(err, &network) {
			return errors.New("PostgreSQL does not answer")
		}
		return errors.New("the connection to PostgreSQL failed")
	}
	out := fmt.Errorf("PostgreSQL refused it with SQLSTATE %s", refused.Code)
	switch refused.Code {
	case "42501":
		out = worker.Permanent(errors.New("the login of the destination may not read or delete rows of this table"))
	case "23503":
		out = worker.Permanent(fmt.Errorf("another table still refers to this person's rows (constraint %s). Remove those rows first", refused.ConstraintName))
	case "28P01", "28000", "3D000":
		out = worker.Permanent(errors.New("PostgreSQL refused the login of the destination"))
	}
	return out
}

// sideTable is the table with the keys of a reload: side_table in transform-worker/postgres_reload.py.
// PostgreSQL cuts names after 63 bytes.
func sideTable(name string) string {
	full := "_cdc_reload_" + name
	if len(full) <= 63 {
		return full
	}
	start := full[:52]
	for !utf8.ValidString(start) {
		start = start[:len(start)-1]
	}
	return fmt.Sprintf("%s_%x", start, sha256.Sum256([]byte(name)))[:len(start)+11]
}
