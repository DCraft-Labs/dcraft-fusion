package oracle

import (
	"fmt"
	"math"
	"testing"
	"time"

	"dcraft/platform/internal/connect/sqlserver/copytest"
)

// New rows are taken from the log. They must be the same as rows that are looked up, and rows that were never
// committed must not show up.
func TestLiveNewRowsFromTheLog(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("PLAIN", `ID NUMBER PRIMARY KEY, N NUMBER, I NUMBER(9), L NUMBER(18), D NUMBER(12,3), NEG NUMBER(5,-2), F FLOAT, V VARCHAR2(4000), C CHAR(5), NV NVARCHAR2(200), NC NCHAR(4),
DT DATE, TS TIMESTAMP(9), LZ TIMESTAMP(3) WITH LOCAL TIME ZONE, R RAW(100), VIRT AS (I * 2)`, "")
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("PLAIN")}
	c.Start()
	row := func(id int, rest string) string {
		return fmt.Sprintf("INSERT INTO PLAIN(ID,N,I,L,D,NEG,F,V,C,NV,NC,DT,TS,LZ,R) VALUES (%d, %s)", id, rest)
	}
	many := func(from, n int) string {
		return fmt.Sprintf(`INSERT INTO PLAIN(ID,N,I,L,D,NEG,F,V,C,NV,NC,DT,TS,LZ,R) SELECT %d + LEVEL, LEVEL / 7, LEVEL, -LEVEL * 1000000007, LEVEL / 8, LEVEL * 100, LEVEL / 3, 'it''s "x"; ' || CHR(10) || 'é 日本 ' || LEVEL, 'ab',
N'日本\\' || LEVEL, N'é', DATE '2026-12-28' + LEVEL / 86400, TIMESTAMP '2026-12-28 01:02:03.123456789' + NUMTODSINTERVAL(LEVEL, 'SECOND'), TIMESTAMP '2026-12-28 10:15:30.120 +05:30', HEXTORAW('00FF')
FROM DUAL CONNECT BY LEVEL <= %d`, from, n)
	}
	c.Expect(l.owner+".PLAIN", 90*time.Second, l.rows("PLAIN"))
	l.do(many(0, 3000),
		row(10001, "1E-130, 0, 0, -0.125, 12345, 0.1, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL"),
		row(10002, "-9.99E120, -5, 999999999999999999, 999999999.999, 0, -1E30, ' ', ' ', N' ', N' ', TO_DATE('-4712-01-01','SYYYY-MM-DD'), TIMESTAMP '0001-01-01 00:00:00', TIMESTAMP '9999-12-31 23:59:59 +00:00', NULL"),
		row(10003, "12345678901234567890123456789012345678, 1, 1, 1, 1, 1, RPAD('x''', 4000, 'é'''), 'abcde', UNISTR('\\D83D\\DE00\\005C'), NULL, NULL, NULL, NULL, HEXTORAW(RPAD('AB', 200, 'AB'))"),
		"BEGIN "+many(20000, 2000)+"; UPDATE PLAIN SET V = 'changed' WHERE ID BETWEEN 20001 AND 20100; DELETE FROM PLAIN WHERE ID BETWEEN 20050 AND 20200; COMMIT; END;",
		"BEGIN "+many(30000, 500)+"; SAVEPOINT s; "+many(40000, 700)+"; ROLLBACK TO s; "+many(50000, 300)+"; COMMIT; END;",
		// One statement that fails after it has stored some rows, and one that leaves out a row by itself.
		"BEGIN "+many(60000, 10)+"; BEGIN INSERT INTO PLAIN(ID, V) SELECT 60016 - LEVEL, 'failed' FROM DUAL CONNECT BY LEVEL <= 8; EXCEPTION WHEN DUP_VAL_ON_INDEX THEN NULL; END; COMMIT; END;",
		`DECLARE TYPE ids IS TABLE OF NUMBER; x ids := ids(70001, 70002, 70001, 70003); BEGIN FORALL i IN 1 .. 4 SAVE EXCEPTIONS INSERT INTO PLAIN(ID, V) VALUES (x(i), 'n' || x(i)); EXCEPTION WHEN OTHERS THEN COMMIT; END;`,
		"BEGIN "+many(80000, 400)+"; ROLLBACK; END;", many(90000, 3000))
	c.Expect(l.owner+".PLAIN", 90*time.Second, l.rows("PLAIN"))
}

// What this login may not see in a query must not come from the log either.
func TestLiveMaskedAndHiddenRowsStayAway(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("MASKED", "ID NUMBER PRIMARY KEY, NAME VARCHAR2(40), CARD VARCHAR2(40)", "")
	l.fresh("HIDDEN", "ID NUMBER PRIMARY KEY, NAME VARCHAR2(40)", "")
	l.admin(fmt.Sprintf(`sqlplus -s / as sysdba <<'X'
ALTER SESSION SET CONTAINER = %[2]s;
BEGIN DBMS_REDACT.ADD_POLICY(object_schema => '%[1]s', object_name => 'MASKED', column_name => 'CARD', policy_name => 'MASK_CARD', function_type => DBMS_REDACT.FULL, expression => '1=1'); END;
/
CREATE OR REPLACE FUNCTION %[1]s.ONLY_SOME(s VARCHAR2, o VARCHAR2) RETURN VARCHAR2 IS BEGIN RETURN 'ID < 100'; END;
/
BEGIN DBMS_RLS.ADD_POLICY('%[1]s', 'HIDDEN', 'ONLY_SOME_ROWS', '%[1]s', 'ONLY_SOME', 'SELECT'); END;
/
X
`, l.owner, settings["pdb"]))
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("MASKED", "HIDDEN")}
	count := func(name string, n int) {
		t.Helper()
		for end := time.Now().Add(60 * time.Second); len(c.Rows(l.owner+"."+name)) != n; time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s has %d rows instead of %d", name, len(c.Rows(l.owner+"."+name)), n)
			}
		}
	}
	l.do("INSERT INTO MASKED VALUES (0, 'first', 'secret 0')", "INSERT INTO HIDDEN VALUES (0, 'first')")
	c.Start()
	count("MASKED", 1)
	count("HIDDEN", 1)
	time.Sleep(3 * time.Second) // the first load has ended, so these rows come from the log
	l.do("INSERT INTO MASKED SELECT LEVEL, 'name ' || LEVEL, 'secret ' || LEVEL FROM DUAL CONNECT BY LEVEL <= 2000",
		"INSERT INTO HIDDEN SELECT LEVEL, 'name ' || LEVEL FROM DUAL CONNECT BY LEVEL <= 2000")
	count("MASKED", 2001)
	count("HIDDEN", 100)
	for _, row := range c.Rows(l.owner + ".MASKED") {
		if one := row.(map[string]any); fmt.Sprint(one["CARD"]) != " " && one["CARD"] != nil && one["CARD"] != "" {
			t.Fatalf("a masked value came through: %v", one["CARD"])
		}
	}
}

// Several sessions read the log at the same time. Transactions that go on over many log files, and rows that
// change again and again or are soon gone, show whether everything is still taken in its order.
func TestLiveManyLogsAtOnce(t *testing.T) { manyAtOnce(t, 1, manyLines) }      // every file is read by itself
func TestLiveOneLogInSlices(t *testing.T) { manyAtOnce(t, math.MaxUint64, 0) } // always divided at SCNs

func manyAtOnce(t *testing.T, bytes uint64, lines int) {
	defer func(b uint64, l int) { pieceBytes, manyLines = b, l }(pieceBytes, manyLines)
	pieceBytes, manyLines = bytes, lines
	l, settings := newLab(t)
	l.fresh("BUSY", "ID NUMBER PRIMARY KEY, N NUMBER, V VARCHAR2(200)", "")
	l.do("INSERT INTO BUSY SELECT LEVEL, 0, 'first' FROM DUAL CONNECT BY LEVEL <= 500")
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("BUSY")}
	c.Start()
	c.Expect(l.owner+".BUSY", 60*time.Second, l.rows("BUSY"))
	time.Sleep(3 * time.Second)
	c.Stop()
	stop := l.switching()
	long := make(chan struct{})
	go func() {
		defer close(long)
		l.do(`BEGIN FOR i IN 1 .. 12 LOOP UPDATE BUSY SET N = N + 1, V = 'long ' || i WHERE ID <= 100; INSERT INTO BUSY VALUES (900000 + i, i, 'long'); DBMS_SESSION.SLEEP(1); END LOOP; COMMIT; END;`,
			`BEGIN UPDATE BUSY SET V = 'never' WHERE ID <= 100; DBMS_SESSION.SLEEP(2); ROLLBACK; END;`)
	}()
	l.do(`BEGIN FOR i IN 1 .. 120 LOOP UPDATE BUSY SET N = i, V = 'short ' || i WHERE ID BETWEEN 200 AND 260; DELETE FROM BUSY WHERE ID = 300 + MOD(i, 7);
INSERT INTO BUSY VALUES (300 + MOD(i, 7), i, 'again'); INSERT INTO BUSY SELECT 1000 * i + LEVEL, i, 'new' FROM DUAL CONNECT BY LEVEL <= 90;
DELETE FROM BUSY WHERE ID BETWEEN 1000 * (i - 25) + 1 AND 1000 * (i - 25) + 80; COMMIT; DBMS_SESSION.SLEEP(0.1); END LOOP; END;`)
	<-long
	stop()
	c.Resume()
	c.Expect(l.owner+".BUSY", 90*time.Second, l.rows("BUSY"))
}
