package oracle

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	ora "github.com/sijms/go-ora/v2"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/sqlserver/copytest"
)

// These tests need an Oracle database that keeps its log (ARCHIVELOG) with supplemental logging:
// CONNECT_TEST_ORACLE=<JSON file with the settings> CONNECT_TEST_REDIS=redis://localhost:6379/9
// "owner" in the file names a user with the same password that may create tables, and
// "owner_service" the service where it connects.

type lab struct {
	*testing.T
	s     *source
	db    *sql.DB
	owner string
}

func newLab(t *testing.T) (*lab, map[string]any) {
	settings := copytest.Settings(t, "CONNECT_TEST_ORACLE")
	src, err := open(context.Background(), connect.Settings(settings))
	if err != nil {
		t.Fatal(err)
	}
	s := connect.Settings(settings)
	db := sql.OpenDB(ready{ora.NewConnector(ora.BuildUrl(s.Str("host"), s.Int("port", 1521), s.Str("owner_service"), s.Str("owner"), s.Str("password"), nil)), ""})
	t.Cleanup(func() { src.Close(); db.Close() })
	return &lab{T: t, s: src.(*source), db: db, owner: strings.ToUpper(s.Str("owner"))}, maps.Clone(settings)
}

func (l *lab) do(statements ...string) {
	l.Helper()
	for _, q := range statements {
		if _, err := l.db.Exec(q); err != nil {
			l.Fatalf("%.300s: %v", q, err)
		}
	}
}

func (l *lab) fresh(name, columns, after string) {
	l.Helper()
	l.db.Exec("DROP TABLE " + name + " CASCADE CONSTRAINTS PURGE")
	l.do("CREATE TABLE "+name+"("+columns+") "+after, "ALTER TABLE "+name+" ADD SUPPLEMENTAL LOG DATA (PRIMARY KEY) COLUMNS")
}

func (l *lab) names(tables ...string) (out []string) {
	for _, t := range tables {
		out = append(out, l.owner+"."+t)
	}
	return out
}

// rows reads the table straight from the source, with the same conversions.
func (l *lab) rows(name string) func() map[string]any {
	return func() map[string]any {
		all, err := l.s.tables(context.Background(), l.owner, name)
		if err != nil || len(all) != 1 {
			l.Fatal(name, len(all), err)
		}
		t := all[tableKey(l.owner, name)]
		query, _ := pageQuery(t, nil, 0)
		rows, err := l.db.Query(strings.Replace(query, "FETCH FIRST 5000 ROWS ONLY", "", 1))
		if err != nil {
			l.Fatal(err)
		}
		defer rows.Close()
		cols, out := t.copied(), map[string]any{}
		raw, into := make([]any, len(readsOf(cols))), make([]any, len(readsOf(cols)))
		for i := range raw {
			into[i] = &raw[i]
		}
		for rows.Next() {
			if err := rows.Scan(into...); err != nil {
				l.Fatal(err)
			}
			row, err := rowOf(cols, raw)
			if err != nil {
				l.Fatal(err)
			}
			key := map[string]any{}
			for _, k := range t.keys {
				key[k] = row[k]
			}
			text, _ := json.Marshal(key)
			out[string(text)] = row
		}
		if rows.Err() != nil {
			l.Fatal(rows.Err())
		}
		return out
	}
}

func TestLiveTypes(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("TYPES", `D DATE, TS TIMESTAMP(6), R RAW(8), C CHAR(4), NV NVARCHAR2(10), N NUMBER, V VARCHAR2(20), Z TIMESTAMP(3) WITH LOCAL TIME ZONE,
I NUMBER(9), BI NUMBER(18), D38 NUMBER(38), DEC NUMBER(12,3), NEG NUMBER(5,-2), F FLOAT, BF BINARY_FLOAT, BD BINARY_DOUBLE, V2 VARCHAR2(4000), NC NCHAR(5), TZ TIMESTAMP(9) WITH TIME ZONE,
RW RAW(2000), YM INTERVAL YEAR TO MONTH, DS INTERVAL DAY(3) TO SECOND(6), CL CLOB, NCL NCLOB, BL BLOB, X XMLTYPE, RI ROWID, VIRT AS (I * 2), INV NUMBER INVISIBLE,
CONSTRAINT TYPES_PK PRIMARY KEY (D, TS, R, C, NV, N, V, Z)`, "")
	full := func(n, nv string) string {
		return `INSERT INTO TYPES(D,TS,R,C,NV,N,V,Z,I,BI,D38,DEC,NEG,F,BF,BD,V2,NC,TZ,RW,YM,DS,CL,NCL,BL,X,RI,INV) VALUES (TO_DATE('2026-12-24 10:15:30','YYYY-MM-DD HH24:MI:SS'),
TIMESTAMP '2026-12-24 10:15:30.123456', HEXTORAW('00FF'), 'ab', ` + nv + `, ` + n + `, 'a''b é', TIMESTAMP '2026-12-24 10:15:30.123 +05:30', 999999999, -999999999999999999, 99999999999999999999999999999999999999,
-0.125, 12345, 0.1, 0.1, 1/3, 'it''s "x" and; ' || CHR(10) || 'é 日本', N'日', TIMESTAMP '2026-07-24 10:15:30.123456789 Europe/Paris', HEXTORAW('DEADBEEF'), INTERVAL '-1-2' YEAR TO MONTH,
INTERVAL '3 04:05:06.789' DAY TO SECOND, TO_CLOB(RPAD('x',4000,'y')) || RPAD('é',3000,'日'), N'日本', HEXTORAW('00AABB'), XMLTYPE('<a>1</a>'), 'AAAR/IAAYAAAAAMAAA', 5)`
	}
	small := "INSERT INTO TYPES(D,TS,R,C,NV,N,V,Z,BF,BD,CL,BL) VALUES (TO_DATE('-4712-01-01','SYYYY-MM-DD'), TIMESTAMP '0001-01-01 00:00:00', HEXTORAW('01'), 'abcd', UNISTR('\\D83D\\DE00'), %s, 'v', TIMESTAMP '2026-01-01 00:00:00 +00:00', BINARY_FLOAT_INFINITY, BINARY_DOUBLE_NAN, EMPTY_CLOB(), EMPTY_BLOB())"
	l.do(full("12345678901234567890.5", "N'日''é'"), full("-0.5", "UNISTR('\\65E5\\005C')"), fmt.Sprintf(small, "1E-130"), fmt.Sprintf(small, "-9.99E120"))
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("TYPES")}
	c.Start()
	c.Expect(l.owner+".TYPES", 90*time.Second, l.rows("TYPES"))
	l.do(full("7", "N'new'"), "UPDATE TYPES SET I = 3, V2 = NULL WHERE N = -0.5", "UPDATE TYPES SET N = N * 10, V = 'moved' WHERE N < -10", "DELETE FROM TYPES WHERE N < 0.1 AND N > 0",
		"DECLARE c CLOB; b BLOB; BEGIN SELECT CL, BL INTO c, b FROM TYPES WHERE N = 7 FOR UPDATE; DBMS_LOB.WRITEAPPEND(c, 3, 'END'); DBMS_LOB.TRIM(b, 1); COMMIT; END;",
		"UPDATE TYPES SET X = XMLTYPE('<b>2</b>') WHERE N = -0.5")
	c.Expect(l.owner+".TYPES", 90*time.Second, l.rows("TYPES"))
	for _, row := range c.Rows(l.owner + ".TYPES") {
		if one := row.(map[string]any); one["V"] == "a'b é" && fmt.Sprint(one["N"]) == "7" {
			one["X"] = strings.TrimSpace(fmt.Sprint(one["X"]))
			for col, want := range map[string]string{"D": "2026-12-24T10:15:30", "TS": "2026-12-24T10:15:30.123456", "R": "AP8=", "C": "ab  ", "Z": "2026-12-24T04:45:30.123Z", "I": "999999999",
				"BI": "-999999999999999999", "D38": strings.Repeat("9", 38), "DEC": "-0.125", "NEG": "12300", "F": "0.1", "TZ": "2026-07-24T08:15:30.123456789Z", "RW": "3q2+7w==", "YM": "-01-02",
				"DS": "+003 04:05:06.789000", "NCL": "日本", "BL": "AA==", "X": "<a>1</a>", "INV": "5"} {
				if got := fmt.Sprint(one[col]); got != want {
					t.Errorf("%s is %q, not %q", col, got, want)
				}
			}
			if s := fmt.Sprint(one["CL"]); !strings.HasSuffix(s, "END") || len([]rune(s)) != 5337 {
				t.Errorf("the large text has %d characters", len([]rune(s)))
			}
		}
	}
}

// The first load runs while rows change, keys move, and the source is stopped again and again.
// One transaction stays open the whole time.
func TestLiveChanges(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("HEAP", "ID NUMBER PRIMARY KEY, V VARCHAR2(40), BIG CLOB", "")
	l.fresh("PAIR", "A NUMBER(9), B VARCHAR2(30), V NUMBER, PRIMARY KEY (A, B)", "ORGANIZATION INDEX")
	l.do("INSERT INTO HEAP SELECT LEVEL * 10, 'first', RPAD('x', 50, 'x') FROM DUAL CONNECT BY LEVEL <= 20000", "INSERT INTO PAIR SELECT TRUNC(ID / 1000), TO_CHAR(ID), 0 FROM HEAP")
	long, err := l.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	keep := func(q string) {
		t.Helper()
		if _, err := long.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	keep("INSERT INTO HEAP VALUES (1000001, 'open since before the load', NULL)")
	keep("DELETE FROM PAIR WHERE A = 199 AND ROWNUM <= 10")
	time.Sleep(8 * time.Second) // Oracle can only look back to a time when the table was there
	stop := l.switching()
	defer stop()
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("HEAP", "PAIR")}
	c.Start()
	for i := range 90 {
		id := rand.IntN(190) * 1000
		switch rand.IntN(8) {
		case 0:
			l.do("UPDATE HEAP SET ID = ID + 10 WHERE ID BETWEEN 190000 AND 300000")
		case 1:
			l.do(fmt.Sprintf("DELETE FROM HEAP WHERE ID BETWEEN %d AND %d", id, id+50))
		case 2:
			l.do(fmt.Sprintf("BEGIN UPDATE HEAP SET V = 'a' WHERE ID = %d; DELETE FROM HEAP WHERE ID = %d; INSERT INTO HEAP VALUES (%d, 'again', NULL); COMMIT; END;", id, id, id))
		case 3:
			l.do(fmt.Sprintf("BEGIN UPDATE HEAP SET V = 'never' WHERE ID BETWEEN %d AND %d; ROLLBACK; END;", id, id+5000))
		case 4:
			l.do(fmt.Sprintf("UPDATE PAIR SET B = B || 'x', V = V + 1 WHERE A = %d AND LENGTH(B) < 25", rand.IntN(190)))
		case 5:
			l.do(fmt.Sprintf("UPDATE PAIR SET A = A + 1000, V = %d WHERE A = %d", i, rand.IntN(190)))
		case 6:
			l.do(fmt.Sprintf("UPDATE HEAP SET BIG = TO_CLOB(RPAD('é', 3000, 'é')) || RPAD('z', 4000, 'z') WHERE ID = %d", id))
		case 7:
			l.do(fmt.Sprintf(`BEGIN INSERT INTO HEAP VALUES (%d, 'kept', NULL); SAVEPOINT s; UPDATE HEAP SET V = 'undone' WHERE ID = %d; DELETE FROM HEAP WHERE ID = %d; UPDATE PAIR SET V = -1 WHERE A = 5;
ROLLBACK TO s; COMMIT; END;`, 2000000+i, 2000000+i, id))
		}
		if i%30 == 29 {
			c.Stop()
			l.do(fmt.Sprintf("DELETE FROM HEAP WHERE ID <= 190000 AND MOD(ID, 700) = %d", i%7*100))
			keep(fmt.Sprintf("INSERT INTO HEAP VALUES (%d, 'also open', NULL)", 1000002+i))
			c.Resume()
		}
	}
	c.Expect(l.owner+".HEAP", 90*time.Second, l.rows("HEAP"))
	if err := long.Commit(); err != nil {
		t.Fatal(err)
	}
	c.Expect(l.owner+".HEAP", 60*time.Second, l.rows("HEAP"))
	c.Expect(l.owner+".PAIR", 60*time.Second, l.rows("PAIR"))
	if n := len(c.Rows(l.owner + ".HEAP")); n < 1000 {
		t.Fatalf("only %d rows", n)
	}
}

func TestLiveNewColumn(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("GROW", "OLD NUMBER, ID NUMBER PRIMARY KEY, V VARCHAR2(20), W NUMBER(5)", "")
	l.do("INSERT INTO GROW SELECT 0, LEVEL, 'a', LEVEL FROM DUAL CONNECT BY LEVEL <= 5")
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("GROW")}
	c.Start()
	c.Expect(l.owner+".GROW", 60*time.Second, l.rows("GROW"))
	c.Stop()
	l.do("UPDATE GROW SET V = 'before' WHERE ID = 1", "DELETE FROM GROW WHERE ID = 3", "ALTER TABLE GROW ADD EXTRA NUMBER DEFAULT 7 NOT NULL", "UPDATE GROW SET V = 'between' WHERE ID = 2")
	c.Resume()
	c.Expect(l.owner+".GROW", 60*time.Second, l.rows("GROW"))
	c.Stop()
	l.do("DELETE FROM GROW WHERE ID = 4", "UPDATE GROW SET ID = 44 WHERE ID = 5", "ALTER TABLE GROW DROP COLUMN OLD", "UPDATE GROW SET EXTRA = 8") // destinations keep what a dropped column held
	c.Resume()
	c.Expect(l.owner+".GROW", 60*time.Second, l.rows("GROW"))
	l.do("ALTER TABLE GROW MODIFY W NUMBER(12)", "UPDATE GROW SET W = 123456789012 WHERE ID = 2", "ALTER TABLE GROW MOVE UPDATE INDEXES", "DELETE FROM GROW WHERE ID = 1", "ALTER TABLE GROW ADD CONSTRAINT GROW_C CHECK (W > 0)", "INSERT INTO GROW(ID) VALUES (9)")
	c.Expect(l.owner+".GROW", 60*time.Second, l.rows("GROW"))
}

func TestLiveEmptied(t *testing.T) {
	l, settings := newLab(t)
	l.db.Exec("DROP TABLE CHILD PURGE")
	l.fresh("PARENT", "ID NUMBER PRIMARY KEY, V NUMBER", "")
	l.fresh("CHILD", "ID NUMBER PRIMARY KEY, P NUMBER REFERENCES PARENT(ID) ON DELETE CASCADE", "")
	l.fresh("PARTED", "ID NUMBER PRIMARY KEY, V NUMBER", "PARTITION BY RANGE (ID) (PARTITION P1 VALUES LESS THAN (10), PARTITION P2 VALUES LESS THAN (20), PARTITION P3 VALUES LESS THAN (MAXVALUE)) ENABLE ROW MOVEMENT")
	fill := []string{"INSERT INTO PARENT SELECT LEVEL, 0 FROM DUAL CONNECT BY LEVEL <= 30", "INSERT INTO CHILD SELECT ID, ID FROM PARENT", "INSERT INTO PARTED SELECT * FROM PARENT"}
	l.do(fill...)
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("PARENT", "CHILD", "PARTED")}
	c.Start()
	all := func() {
		t.Helper()
		for _, name := range []string{"PARENT", "CHILD", "PARTED"} {
			c.Expect(l.owner+"."+name, 60*time.Second, l.rows(name))
		}
	}
	all()
	l.do("DELETE FROM PARENT WHERE ID = 7", "UPDATE PARTED SET ID = 15 + 100 WHERE ID = 5", "ALTER TABLE PARTED DROP PARTITION P2 UPDATE INDEXES", "INSERT INTO PARTED VALUES (12, 1)")
	all()
	l.do("INSERT INTO PARENT VALUES (100, 1)", "TRUNCATE TABLE PARENT CASCADE", "INSERT INTO PARENT VALUES (200, 1)", "INSERT INTO CHILD VALUES (200, 200)")
	all()
	l.do("ALTER TABLE PARTED SPLIT PARTITION P3 AT (25) INTO (PARTITION P3A, PARTITION P3B) UPDATE INDEXES", "UPDATE PARTED SET V = 5", "TRUNCATE TABLE PARTED", "INSERT INTO PARTED VALUES (1, 1)")
	all()
}

// The table changes and is emptied in part while its first load runs.
func TestLiveChangedDuringTheLoad(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("BUSY", "ID NUMBER PRIMARY KEY, V VARCHAR2(200)", "PARTITION BY RANGE (ID) (PARTITION P1 VALUES LESS THAN (1000), PARTITION P2 VALUES LESS THAN (MAXVALUE))")
	l.do("INSERT INTO BUSY SELECT LEVEL, RPAD('x', 200, 'x') FROM DUAL CONNECT BY LEVEL <= 60000")
	time.Sleep(6 * time.Second)
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("BUSY")}
	c.Start()
	for i := range 10 {
		l.do(fmt.Sprintf("DELETE FROM BUSY WHERE ID BETWEEN %d AND %d", i*6000+10, i*6000+20), fmt.Sprintf("UPDATE BUSY SET V = 'early' WHERE ID BETWEEN %d AND %d", i*6000+21, i*6000+40))
		switch i {
		case 3:
			l.do("ALTER TABLE BUSY ADD EXTRA NUMBER DEFAULT 4")
		case 6:
			l.do("ALTER TABLE BUSY DROP PARTITION P1 UPDATE INDEXES")
		}
		time.Sleep(200 * time.Millisecond)
	}
	c.Expect(l.owner+".BUSY", 60*time.Second, l.rows("BUSY"))
}

// People are warned before changes are deleted that were not read, so the reader tells what is still there.
func TestLiveKept(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("KEPT", "ID NUMBER PRIMARY KEY", "")
	l.do("INSERT INTO KEPT VALUES (1)")
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("KEPT")}
	c.Start()
	told := c.Log(90 * time.Second)
	if age := time.Since(time.UnixMilli(int64(told["read_until_ms"].(float64)))); age < -time.Minute || age > time.Hour {
		t.Errorf("read until %v ago", age)
	}
	if told["kept_seconds"] == nil && told["note"] != allThere || told["kept_seconds"] != nil && told["note"] != keepLonger {
		t.Errorf("told %v", told)
	}
}
