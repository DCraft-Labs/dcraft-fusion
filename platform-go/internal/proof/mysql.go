package proof

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/worker"
	"github.com/go-sql-driver/mysql"
)

type mysqlSource struct {
	db           *sql.DB
	conn         *sql.Conn
	at           *address
	schema, name string
}

func openMySQL(ctx context.Context, t *task) (dialect, error) {
	c := mysql.NewConfig()
	c.User, c.Passwd = t.Source.Username, t.Source.Password
	c.Net, c.Addr = "tcp", net.JoinHostPort(t.Source.Host, strconv.Itoa(t.Source.Port))
	c.DBName = t.Source.Database
	c.DialFunc = connect.Dial // not into this installation
	c.Timeout, c.ReadTimeout, c.WriteTimeout = connectTime, 2*statementTime, statementTime
	c.InterpolateParams = true // answers then come as text, which keeps every digit
	c.Logger = &mysql.NopLogger{}
	var err error
	if c.TLS, err = t.Source.tlsConfig(); err != nil {
		return nil, err
	}
	if c.TLS == nil && setting(t.Source.SSLConfig, "ssl_mode") != "disable" {
		c.TLSConfig = "preferred"
	}
	connector, err := mysql.NewConnector(c)
	if err != nil {
		return nil, worker.Permanent(errors.New("the source's connection settings cannot be used"))
	}
	m := &mysqlSource{db: sql.OpenDB(connector), at: &t.Source, schema: t.SourceSchema, name: t.SourceTable}
	if m.schema == "" {
		m.schema = t.Source.Database
	}
	m.db.SetMaxOpenConns(1)
	if m.conn, err = m.db.Conn(ctx); err != nil {
		m.db.Close()
		return nil, fmt.Errorf("connect to the source: %w", t.Source.clean(err))
	}
	for _, set := range []string{"SET SESSION TRANSACTION READ ONLY", "SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED", "SET SESSION time_zone = '+00:00'"} {
		if _, err = m.conn.ExecContext(ctx, set); err != nil {
			m.close()
			return nil, fmt.Errorf("prepare the source session: %w", err)
		}
	}
	if _, err = m.conn.ExecContext(ctx, fmt.Sprintf("SET SESSION max_execution_time = %d", statementTime.Milliseconds())); err != nil {
		_, err = m.conn.ExecContext(ctx, fmt.Sprintf("SET SESSION max_statement_time = %d", int(statementTime.Seconds()))) // MariaDB
	}
	if err != nil {
		m.close()
		return nil, worker.Permanent(errors.New("the source does not support a time limit for queries, so it is not read"))
	}
	return m, nil
}

func (m *mysqlSource) close() {
	if m.conn != nil {
		m.conn.Close()
	}
	m.db.Close()
}

func (m *mysqlSource) query(ctx context.Context, q string, args []any, each func([][]byte) error) error {
	rows, err := m.conn.QueryContext(ctx, q, args...)
	if err != nil {
		return m.explain(err)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return m.explain(err)
	}
	raw := make([]sql.RawBytes, len(names))
	into, row := make([]any, len(names)), make([][]byte, len(names))
	for i := range raw {
		into[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return m.explain(err)
		}
		for i := range raw {
			row[i] = raw[i]
		}
		if err := each(row); err != nil {
			return err
		}
	}
	return m.explain(rows.Err())
}

// explain drops texts that may quote a row's values.
func (m *mysqlSource) explain(err error) error {
	var e *mysql.MySQLError
	if !errors.As(err, &e) {
		return m.at.clean(err)
	}
	switch e.Number {
	case 3024, 1317, 1969: // time limit, interrupted
		return errSlow
	case 1142, 1143, 1044, 1045, 1227: // no permission
		return worker.Permanent(m.at.clean(err))
	case 1146, 1054: // no such table or column
		return m.at.clean(err)
	}
	return fmt.Errorf("the source refused a query with MySQL error %d", e.Number)
}

func (m *mysqlSource) columns(ctx context.Context) (out []sourceColumn, err error) {
	err = m.query(ctx, `SELECT column_name, data_type FROM information_schema.columns
WHERE table_schema = ? AND table_name = ? ORDER BY ordinal_position`, []any{m.schema, m.name}, func(r [][]byte) error {
		typ := strings.ToLower(string(r[1]))
		out = append(out, sourceColumn{name: string(r[0]), kind: mysqlKind(typ), typeName: typ})
		return nil
	})
	return out, err
}

func mysqlKind(typ string) kind {
	switch typ {
	case "tinyint", "smallint", "mediumint", "int", "bigint", "year", "bit":
		return kWhole
	case "decimal", "numeric":
		return kDecimal
	case "float":
		return kReal32
	case "double":
		return kReal64
	case "date":
		return kDate
	case "datetime":
		return kMoment
	case "timestamp":
		return kMomentZone
	case "time":
		return kClock
	case "json":
		return kJSON
	case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob", "geometry", "point", "linestring",
		"polygon", "multipoint", "multilinestring", "multipolygon", "geometrycollection", "geomcollection", "vector":
		return kBytes
	}
	return kText
}

func (m *mysqlSource) uniqueKeys(ctx context.Context) (out [][]string, err error) {
	usable, last := []bool{}, ""
	err = m.query(ctx, `SELECT index_name, column_name, nullable, sub_part FROM information_schema.statistics
WHERE table_schema = ? AND table_name = ? AND non_unique = 0 ORDER BY index_name <> 'PRIMARY', index_name, seq_in_index`,
		[]any{m.schema, m.name}, func(r [][]byte) error {
			if len(out) == 0 || string(r[0]) != last {
				out, usable, last = append(out, nil), append(usable, true), string(r[0])
			}
			i := len(out) - 1
			if r[1] == nil || strings.EqualFold(string(r[2]), "yes") || r[3] != nil {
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

func (m *mysqlSource) table() string         { return m.quote(m.schema) + "." + m.quote(m.name) }
func (m *mysqlSource) quote(n string) string { return "`" + strings.ReplaceAll(n, "`", "``") + "`" }
func (m *mysqlSource) rowCompare() bool      { return false }

func (m *mysqlSource) selected(c sourceColumn) string {
	switch c.typeName {
	case "float": // MySQL shows only six digits of a float
		return "(" + m.quote(c.name) + " + 0e0)"
	case "bit":
		return "(" + m.quote(c.name) + " + 0)"
	}
	return m.quote(c.name)
}

func (m *mysqlSource) text(k kind, raw []byte) string {
	if k == kBytes {
		return base64.StdEncoding.EncodeToString(raw)
	}
	return string(raw)
}

func (m *mysqlSource) holder(_ int, c sourceColumn) string {
	if c.kind == kDecimal {
		return "CAST(? AS DECIMAL(65,30))"
	}
	return "?"
}

// arg gives whole numbers as numbers: MySQL would compare text with them as rounded floats.
func (m *mysqlSource) arg(c sourceColumn, text string) any {
	switch c.kind {
	case kBytes:
		return []byte(text)
	case kWhole:
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n
		}
		if n, err := strconv.ParseUint(text, 10, 64); err == nil {
			return n
		}
	}
	return text
}

func (m *mysqlSource) keyProblem(c sourceColumn) string {
	switch c.typeName {
	case "enum", "set", "bit", "float", "double", "json":
		return "its type is " + c.typeName
	}
	return ""
}

// position is the end of the binary log. A change is in the log before other sessions can see it.
func (m *mysqlSource) position(ctx context.Context) (pos contract.Pos, err error) {
	ctx, cancel := context.WithTimeout(ctx, statementTime)
	defer cancel()
	read := func(r [][]byte) error {
		file := string(r[0])
		n, err := strconv.ParseUint(file[strings.LastIndexByte(file, '.')+1:], 10, 64)
		if err != nil {
			return errors.New("the name of the source's log file has no number")
		}
		end, err := strconv.ParseUint(string(r[1]), 10, 64)
		pos = contract.Pos{n, end, 0}
		return err
	}
	if err = m.query(ctx, "SHOW BINARY LOG STATUS", nil, read); err != nil {
		err = m.query(ctx, "SHOW MASTER STATUS", nil, read) // before MySQL 8.4, and MariaDB
	}
	if err == nil && pos == (contract.Pos{}) {
		err = errors.New("the source keeps no binary log")
	}
	return pos, err
}
