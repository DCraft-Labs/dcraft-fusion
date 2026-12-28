package oracle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

// Operations of V$LOGMNR_CONTENTS.
const (
	opInsert   = 1
	opDelete   = 2
	opUpdate   = 3
	opDDL      = 5
	opCommit   = 7
	opLobWrite = 10
	opLobTrim  = 11
	opLobErase = 29
	opMissing  = 34
	opRollback = 36
	opXML      = 68
	opUnknown  = 255
)

// line is one row of V$LOGMNR_CONTENTS.
type line struct {
	scn      uint64
	xid      string
	op       int
	undone   bool // part of a rollback
	place    string
	more     bool // the text goes on in the next line
	object   int64
	schema   string
	table    string
	sql      string
	at       time.Time
	mismatch bool // LogMiner no longer knows how the table looked then
	ready    *parsed
}

const contents = `SELECT TO_CHAR(SCN), RAWTOHEX(XID), OPERATION_CODE, ROLLBACK, NVL(RS_ID, '-'), CSF, NVL(DATA_OBJ#, 0), NVL(SEG_OWNER, '-'), NVL(TABLE_NAME, '-'), SQL_REDO,
  TO_CHAR(TIMESTAMP, 'YYYY-MM-DD HH24:MI:SS'), STATUS FROM V$LOGMNR_CONTENTS WHERE `

// miner has the session that LogMiner works in.
type miner struct {
	*source
	conn  *sql.Conn
	since time.Time
	shift time.Duration // the server's clock is this much ahead of UTC
}

func (m *miner) close() {
	if m.conn != nil {
		_ = m.conn.Raw(func(any) error { return errors.New("done") })
		m.conn.Close()
		m.conn = nil
	}
}

func (m *miner) open(ctx context.Context) error {
	if m.conn != nil && time.Since(m.since) < time.Hour { // LogMiner's sessions grow
		return nil
	}
	m.close()
	c, err := m.mine.Conn(ctx)
	if err != nil {
		return explain(err)
	}
	m.conn, m.since = c, time.Now()
	return nil
}

// read gives every line of the log between two SCNs, both included, to do, some at a time and in their order.
func (m *miner) read(ctx context.Context, files []file, from, to uint64, where string, do func([]line) error) error {
	if err := m.open(ctx); err != nil {
		return err
	}
	fail := func(err error) error {
		defer m.close()
		switch code(err) {
		case 1031, 942, 6550, 1039:
			return connect.Fatal(fmt.Errorf("the login may not use LogMiner. As SYS run: GRANT LOGMINING TO %s%s; GRANT EXECUTE ON SYS.DBMS_LOGMNR TO %s%s; GRANT SELECT ON SYS.V_$LOGMNR_CONTENTS TO %s%s",
				m.grantee(), m.container(), m.grantee(), m.container(), m.grantee(), m.container()))
		case 308, 334, 1284, 1291, 1292, 27037, 1346:
			return fmt.Errorf("a log file could not be opened (ORA-%05d). If this does not pass, it was removed or moved without telling Oracle: bring it back, or load this source again", code(err))
		}
		return explain(err)
	}
	var minutes int
	if err := m.conn.QueryRowContext(ctx, "SELECT ROUND((CAST(SYSTIMESTAMP AS DATE) - CAST(SYS_EXTRACT_UTC(SYSTIMESTAMP) AS DATE)) * 1440) FROM DUAL").Scan(&minutes); err != nil {
		return fail(err)
	}
	m.shift = time.Duration(minutes) * time.Minute
	for i, f := range files {
		how := "SYS.DBMS_LOGMNR.ADDFILE"
		if i == 0 {
			how = "SYS.DBMS_LOGMNR.NEW"
		}
		if _, err := m.conn.ExecContext(ctx, "BEGIN SYS.DBMS_LOGMNR.ADD_LOGFILE(LOGFILENAME => :1, OPTIONS => "+how+"); END;", f.path); err != nil {
			return fail(err)
		}
	}
	if _, err := m.conn.ExecContext(ctx, `BEGIN SYS.DBMS_LOGMNR.START_LOGMNR(STARTSCN => TO_NUMBER(:1), ENDSCN => TO_NUMBER(:2),
OPTIONS => SYS.DBMS_LOGMNR.DICT_FROM_ONLINE_CATALOG + SYS.DBMS_LOGMNR.NO_SQL_DELIMITER); END;`, strconv.FormatUint(from, 10), strconv.FormatUint(to, 10)); err != nil {
		return fail(err)
	}
	asked, stop := context.WithCancel(ctx) // LogMiner can be silent for long
	defer stop()
	rows, err := m.conn.QueryContext(asked, contents+where)
	if err != nil {
		return fail(err)
	}
	err = m.lines(ctx, rows, func(some []line) error {
		err := do(some)
		if err != nil {
			stop()
		}
		return err
	})
	rows.Close()
	if err != nil {
		if code(err) != 0 {
			return fail(err)
		}
		m.close()
		return err
	}
	if _, err := m.conn.ExecContext(ctx, "BEGIN SYS.DBMS_LOGMNR.END_LOGMNR; END;"); err != nil {
		return fail(err)
	}
	return nil
}

var errOverwritten = errors.New("Oracle overwrote a log file while it was read. It is read again from its archived copy")

const (
	linesOnce = 2000 // lines that are handed on together
	bytesOnce = 512 << 10
)

// lines reads on while do works on the lines before.
func (m *miner) lines(ctx context.Context, rows *sql.Rows, do func([]line) error) error {
	type part struct {
		lines []line
		err   error
	}
	return spread.Ahead(ctx, 3, func(context.Context) (p part, more bool) {
		for size := 0; len(p.lines) < linesOnce && size < bytesOnce; {
			l, ok, err := m.line(rows)
			if err != nil || !ok {
				p.err = err
				return p, false
			}
			p.lines, size = append(p.lines, l), size+len(l.sql)
		}
		return p, true
	}, func(p part) error {
		if err := do(p.lines); err != nil {
			return err
		}
		return p.err
	})
}

// line reads the next line and joins a text that was cut into several.
func (m *miner) line(rows *sql.Rows) (line, bool, error) {
	var first line
	var text strings.Builder
	for open := false; rows.Next(); {
		var l line
		var num, at string
		var undone, more, status int
		var redo sql.NullString
		if err := rows.Scan(&num, &l.xid, &l.op, &undone, &l.place, &more, &l.object, &l.schema, &l.table, &redo, &at, &status); err != nil {
			return l, false, err
		}
		var err error
		if l.scn, err = scn(num); err != nil {
			return l, false, err
		}
		when, err := time.Parse(time.DateTime, at)
		if err != nil {
			return l, false, errors.New("a line of the log has no valid time")
		}
		l.undone, l.more, l.sql, l.at, l.mismatch = undone == 1, more == 1, redo.String, when.Add(-m.shift), status == 2
		switch {
		case !open && !l.more:
			return l, true, nil
		case !open:
			first, open = l, true
		case l.place != first.place || l.op != first.op:
			return l, false, errors.New("a long line of the log is not complete")
		}
		text.WriteString(l.sql)
		if !l.more {
			first.sql = text.String()
			return first, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return first, false, err
	}
	if first.more {
		return first, false, errors.New("a long line of the log is not complete")
	}
	return first, false, nil
}

// wherever is the condition for the lines that matter for these tables.
func (s *source) wherever(tables []*table) string {
	inside, ends := "", fmt.Sprintf("OPERATION_CODE IN (%d, %d)", opCommit, opRollback)
	if s.pdb != "" {
		inside = "SRC_CON_NAME = " + text(s.pdb) + " AND "
		if s.ownUndo { // else the numbers of transactions are unique in the whole database
			ends = "(" + inside + ends + ")"
		}
	}
	names, ids := map[string][]string{}, []string{}
	for _, t := range tables {
		names[t.schema] = append(names[t.schema], text(t.name))
		ids = append(ids, strconv.FormatInt(t.id, 10))
	}
	var or []string
	for schema, list := range names {
		for _, part := range parts(list, 900) {
			or = append(or, "SEG_OWNER = "+text(schema)+" AND TABLE_NAME IN ("+strings.Join(part, ", ")+")")
		}
	}
	for _, part := range parts(ids, 900) { // also under a name that it had before
		or = append(or, "DATA_OBJ# IN ("+strings.Join(part, ", ")+")")
	}
	return fmt.Sprintf(`%s OR OPERATION_CODE = %d OR (%s(
  ((ROLLBACK = 1 OR OPERATION_CODE NOT IN (0, 6, 7, 9, 25, 36, 70, 71)) AND (%s))
  OR (OPERATION_CODE = %d AND UPPER(SUBSTR(SQL_REDO, 1, 4000)) LIKE '%%TRUNCATE%%CASCADE%%')))`, ends, opMissing, inside, strings.Join(or, " OR "), opDDL)
}

func parts[T any](list []T, size int) (out [][]T) {
	for len(list) > size {
		out, list = append(out, list[:size]), list[size:]
	}
	if len(list) > 0 {
		out = append(out, list)
	}
	return out
}

// position is the place of a line in the log. RS_ID holds the log file, block and byte in it.
func (l line) position() (contract.Pos, error) {
	p := strings.Split(strings.TrimPrefix(strings.TrimSpace(l.place), "0x"), ".")
	if len(p) != 3 {
		return contract.Pos{}, errors.New("a line of the log has no place in it")
	}
	block, err := strconv.ParseUint(p[1], 16, 32)
	if err != nil {
		return contract.Pos{}, errors.New("a line of the log has no place in it")
	}
	at, err := strconv.ParseUint(p[2], 16, 16)
	if err != nil {
		return contract.Pos{}, errors.New("a line of the log has no place in it")
	}
	return contract.Pos{l.scn, block<<16 | at, 0}, nil
}

// behind is the second part of a position after everything that was committed at an SCN.
const behind = 1 << 48

func safe(scn uint64) contract.Pos { return contract.Pos{scn, behind, 0} }
