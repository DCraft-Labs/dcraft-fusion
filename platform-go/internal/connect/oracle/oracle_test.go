package oracle

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

func sample() *table {
	return &table{id: 7, schema: "S", name: "T", keys: []string{"ID", "B"}, primary: true, columns: []column{
		{name: "V", kind: "VARCHAR2", at: 1}, {name: "ID", kind: "NUMBER", at: 2}, {name: "B", kind: "NVARCHAR2", at: 3}, {name: "L", kind: "CLOB", at: 4}, {name: "W", kind: "NUMBER", virtual: true}}}
}

func newWindow(sent uint64) (*window, *progress) {
	k, p := tableKey("S", "T"), &progress{Object: 7, Places: []int{2, 3}}
	return &window{r: &reader{source: &source{charset: "AL32UTF8"}, order: []string{k}, number: map[string]int{k: 0}, wanted: map[string]connect.Wanted{k: {Schema: "S", Name: "T"}},
		known: map[string]*table{k: sample()}, open: map[string]*pile{}, passed: map[string]bool{}, st: state{At: sent, Tables: map[string]*progress{k: p}}}}, p
}

func (w *window) feed(t *testing.T, lines ...line) {
	t.Helper()
	for i, l := range lines {
		if l.place == "" {
			l.place = fmt.Sprintf(" 0x000001.%08x.0010 ", i+1)
		}
		if l.op != opCommit && l.op != opRollback && l.table == "" {
			l.schema, l.table, l.object = "S", "T", 7
		}
		if err := w.line(l); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
	}
}

func (w *window) sent(t *testing.T) (out []string) {
	t.Helper()
	var last contract.Pos
	if err := w.done.each(func(k key) error {
		if k.Pos.Compare(last) <= 0 {
			t.Errorf("the position went from %v to %v", last, k.Pos)
		}
		last = k.Pos
		out = append(out, fmt.Sprint(k.Pos[0], ":", strings.Join(k.Values, "/"), map[bool]string{true: "emptied"}[k.Emptied]))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

const x1, x1Late, x2, x3 = "0100020003000000", "01000200FFFFFFFF", "0200020003000000", "0300020003000000"

func ins(scn uint64, xid, id string) line {
	return line{scn: scn, xid: xid, op: opInsert, sql: `insert into "S"."T"("V","ID","B") values ('x','` + id + `','b')`}
}

func TestOnlyCommittedChangesInTheOrderOfCommits(t *testing.T) {
	w, _ := newWindow(0)
	w.feed(t, ins(10, x1, "1"), ins(11, x2, "2"), ins(12, x3, "3"), ins(12, x1Late, "4"),
		line{scn: 13, xid: x2, op: opCommit}, line{scn: 14, xid: x3, op: opRollback},
		line{scn: 15, xid: x2, op: opCommit}, // a transaction without rows of ours
		line{scn: 16, xid: x1, op: opCommit}, ins(17, x2, "5"))
	if got := w.sent(t); !slices.Equal(got, []string{"13:2/b", "16:1/b", "16:4/b"}) {
		t.Errorf("got %v", got)
	}
	if from := w.r.oldest(18); from != 17 {
		t.Errorf("a restart would begin at %d and lose the open transaction", from)
	}
}

func TestARestartSkipsWhatWasSent(t *testing.T) {
	w, _ := newWindow(13)
	w.feed(t, ins(10, x1, "1"), ins(11, x2, "2"), line{scn: 13, xid: x2, op: opCommit}, line{scn: 16, xid: x1, op: opCommit})
	if got := w.sent(t); !slices.Equal(got, []string{"16:1/b"}) {
		t.Errorf("got %v", got)
	}
}

func TestAReusedSlotEndsTheFormerTransaction(t *testing.T) {
	w, _ := newWindow(0)
	w.feed(t, ins(10, x1, "1"), ins(20, "0100020004000000", "2"), line{scn: 21, xid: "0100020004000000", op: opRollback})
	if got := w.sent(t); !slices.Equal(got, []string{"20:1/b"}) {
		t.Errorf("got %v", got)
	}
}

func TestAChangedKeyTouchesBothRows(t *testing.T) {
	w, _ := newWindow(0)
	w.feed(t, line{scn: 1, xid: x1, op: opUpdate, sql: `update "S"."T" a set a."ID" = '2', a."V" = 'where "ID" = ''9''' where a."ID" = '1' and a."B" = UNISTR('\65E5') and a.ROWID = 'AAA'`},
		line{scn: 2, xid: x1, op: opDelete, sql: `delete from "S"."T" where "V" IS NULL and "ID" = '-.5' and "B" = 'b' and ROWID = 'AAA'`},
		line{scn: 3, xid: x1, op: opLobWrite, sql: `declare loc_c CLOB; begin select "L" into loc_c from "S"."T" where "ID" = '7' and "B" = 'b' for update; dbms_lob.write(loc_c, 1, 1, 'x'); end`},
		line{scn: 4, xid: x1, op: opCommit})
	if got := w.sent(t); !slices.Equal(got, []string{"4:1/日", "4:2/日", "4:-0.5/b", "4:7/b"}) {
		t.Errorf("got %v", got)
	}
}

func TestRowsFromBeforeAChangeOfTheTable(t *testing.T) {
	w, p := newWindow(0)
	old := line{scn: 1, xid: x1, op: opDelete, mismatch: true, sql: `delete from "S"."T" where "COL 5" = HEXTORAW('78') and "COL 6" = HEXTORAW('c102') and "COL 7" = HEXTORAW('65e5')`}
	p.Places = []int{6, 7}
	w.feed(t, old, line{scn: 2, xid: x2, op: opDDL, sql: `ALTER TABLE t DROP COLUMN a`}, line{scn: 3, xid: x1, op: opCommit})
	if got := w.sent(t); !slices.Equal(got, []string{"3:1/日"}) {
		t.Errorf("got %v", got)
	}
	old.scn, old.schema, old.table, old.object, old.place = 4, "S", "T", 7, "0x1.1.1"
	if err := w.line(old); err == nil {
		t.Error("a row was read by a layout that is not known")
	}
}

func TestStatementsThatEmptyATable(t *testing.T) {
	for sql, want := range map[string]string{
		`truncate table "t"`:                             "emptied",
		`ALTER TABLE t DROP PARTITION p1 UPDATE INDEXES`: "emptied, refill",
		`alter table t split partition p at (5)`:         "emptied, refill",
		`ALTER TABLE t ADD ("DROP PARTITION" NUMBER)`:    "",
		`COMMENT ON TABLE t IS 'truncate table t'`:       "",
		`ALTER TABLE t MOVE PARTITION p1`:                "",
	} {
		w, _ := newWindow(0)
		w.feed(t, line{scn: 5, xid: x1, op: opDDL, sql: sql})
		got := ""
		_ = w.done.each(func(k key) error {
			if got = "emptied"; k.Refill {
				got += ", refill"
			}
			return nil
		})
		if got != want {
			t.Errorf("%s: %q, not %q", sql, got, want)
		}
	}
	w, _ := newWindow(0)
	w.r.known[w.r.order[0]].cascades = true
	w.feed(t, line{scn: 5, xid: x1, op: opDDL, schema: "S", table: "PARENT", object: 9, sql: "truncate table parent cascade"})
	if len(w.sent(t)) != 1 {
		t.Error("the referring table was not emptied")
	}
}

func TestWhatCannotBeReadStops(t *testing.T) {
	for name, lines := range map[string][]line{
		"no key":        {{op: opUpdate, sql: `update "S"."T" set "V" = 'secret' where "V" = 'x'`}},
		"unsupported":   {{op: opUnknown, sql: "Unsupported"}},
		"missing log":   {{op: opMissing}},
		"new operation": {{op: 99}},
		"XML, no key":   {{op: opUpdate}, {op: opCommit}},
		"broken":        {{op: opInsert, sql: `insert into "S"."T"("ID","B") values ('secret`}},
	} {
		w, _ := newWindow(0)
		var err error
		for _, l := range lines {
			l.scn, l.xid, l.place, l.schema, l.table, l.object = 5, x1, "0x1.1.1", "S", "T", 7
			if err == nil {
				err = w.line(l)
			}
		}
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: got %v", name, err)
		}
	}
	w, _ := newWindow(0)
	w.feed(t, line{op: opUpdate, scn: 1, xid: x1}, line{op: opXML, scn: 1, xid: x1, sql: `XML DOC BEGIN:  select "X" from "S"."T" where "ID" = '1' and "B" = 'b'`}, line{op: opCommit, scn: 2, xid: x1})
	if got := w.sent(t); !slices.Equal(got, []string{"2:1/b"}) {
		t.Errorf("got %v", got)
	}
}

func TestLogFilesWithoutAHole(t *testing.T) {
	a := func(seq, first, next uint64) file { return file{seq: seq, first: first, next: next, bytes: 1} }
	o := func(seq, first, next uint64) file { f := a(seq, first, next); f.online = true; return f }
	for name, one := range map[string]struct {
		archived, online []file
		from, to         uint64
		want             string
	}{
		"online only":           {nil, []file{o(5, 50, 60), o(6, 60, math.MaxUint64)}, 61, 65, "6o 65"},
		"archived is preferred": {[]file{a(5, 50, 60)}, []file{o(5, 50, 60), o(6, 60, math.MaxUint64)}, 55, 65, "5 6o 65"},
		"begins exactly there":  {[]file{a(5, 50, 60), a(4, 40, 50)}, []file{o(6, 60, math.MaxUint64)}, 50, 59, "5 59"},
		"the first is gone":     {[]file{a(5, 50, 60)}, []file{o(6, 60, math.MaxUint64)}, 49, 65, "false"},
		"one between is gone":   {[]file{a(4, 40, 50)}, []file{o(6, 60, math.MaxUint64)}, 45, 65, "false"},
		"the last is not there": {[]file{a(4, 40, 50)}, nil, 45, 65, "false"},
	} {
		files, end, ok := cover(one.archived, one.online, one.from, one.to)
		got := ""
		for _, f := range files {
			got += fmt.Sprint(f.seq) + map[bool]string{true: "o "}[f.online]
			if !f.online {
				got += " "
			}
		}
		if got += fmt.Sprint(end); !ok {
			got = "false"
		}
		if got != one.want {
			t.Errorf("%s: %s, not %s", name, got, one.want)
		}
	}
	big := []file{{seq: 1, first: 1, next: 10, bytes: windowBytes}, {seq: 2, first: 10, next: 20, bytes: 1}}
	if files, end, ok := cover(big, nil, 1, 15); !ok || len(files) != 1 || end != 9 {
		t.Errorf("a long part was not cut at the end of a file: %d %d", len(files), end)
	}
}

func TestALargeTransactionWaitsOnTheDisk(t *testing.T) {
	p, n := &pile{}, 2*heldKeys+7
	for i := range n {
		if err := p.add(key{Values: []string{fmt.Sprint(i), "é\x1f"}, Pos: contract.Pos{math.MaxUint64, 1, uint64(i)}}); err != nil {
			t.Fatal(err)
		}
	}
	if p.file == nil || len(p.held) > heldKeys || p.len() != n {
		t.Fatalf("%d keys are in memory", len(p.held))
	}
	kept := 0
	for _, b := range p.blocks {
		kept += b.keys
	}
	if kept+len(p.held) != n {
		t.Fatalf("%d keys are in the blocks", kept)
	}
	i := 0
	if err := p.each(func(k key) error {
		if k.Values[0] != fmt.Sprint(i) || k.Values[1] != "é\x1f" || k.Pos != (contract.Pos{math.MaxUint64, 1, uint64(i)}) {
			t.Fatalf("key %d came back as %v", i, k)
		}
		i++
		return nil
	}); err != nil || i != n {
		t.Fatal(i, err)
	}
	p.close()
}

func TestRowsOnTheDiskStayTheSame(t *testing.T) {
	p, want := &pile{}, map[string]int{}
	defer p.close()
	for i := range 3 * blockKeys {
		row := []any{json.Number(fmt.Sprintf("%d.10", i)), "<é&\x00\u2028>" + strings.Repeat("x", i%3000), nil, true}
		want[fmt.Sprint(row)]++
		if err := p.add(key{Table: i % 3, Values: []string{fmt.Sprint(i)}, Row: row, Shape: i, At: int64(i)}); err != nil {
			t.Fatal(err)
		}
		if i%blockKeys == 77 {
			if err := p.store(); err != nil || len(p.held) != 0 || p.bytes != 0 {
				t.Fatal(len(p.held), err)
			}
		}
	}
	if len(p.blocks) < 6 { // some end because of their bytes
		t.Errorf("%d blocks", len(p.blocks))
	}
	i := 0
	if err := p.each(func(k key) error {
		if k.Table != i%3 || k.Shape != i || k.At != int64(i) || k.Values[0] != fmt.Sprint(i) || want[fmt.Sprint(k.Row)] != 1 {
			t.Fatalf("row %d came back as %v", i, k)
		}
		i++
		return nil
	}); err != nil || i != 3*blockKeys {
		t.Fatal(i, err)
	}
	p.blocks[1].keys++
	if err := p.each(func(key) error { return nil }); err == nil {
		t.Error("nobody noticed that a row is missing")
	}
}

func TestSettleAfterARestart(t *testing.T) {
	p := progress{Phase: loading, After: []string{"5"}, Begin: 3}
	if p.settle(false, 9); p.Phase != loading || len(p.After) != 1 || p.Begin != 3 {
		t.Errorf("the load did not go on: %+v", p)
	}
	if p.settle(true, 9); p.Phase != "" {
		t.Errorf("a finished load began again: %+v", p)
	}
	p.repeat()
	if p.settle(false, 9); p.Phase != loading || p.Begin != 9 || !p.Again {
		t.Errorf("a new connection got no first load: %+v", p)
	}
}

func TestNumbersStayExact(t *testing.T) {
	for in, want := range map[string]string{"-.5": "-0.5", ".10": "0.1", "1E-130": "0." + strings.Repeat("0", 129) + "1", "-9.99E+125": "-999" + strings.Repeat("0", 123), "0": "0", "-0": "0", "100": "100",
		"12345678901234567890123456789012345678": "12345678901234567890123456789012345678", "1.2E1": "12"} {
		if got, err := number(in); err != nil || got != want {
			t.Errorf("%s: %s %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "x", "1E999", "."} {
		if got, err := number(bad); err == nil {
			t.Errorf("%q became %s", bad, got)
		}
	}
	// As SELECT DUMP(n, 16) shows them.
	for want, raw := range map[string][]byte{"0": {0x80}, "1": {0xc1, 2}, "100": {0xc2, 2}, "123.45": {0xc2, 2, 24, 46}, "0.5": {0xc0, 51}, "-1": {0x3e, 100, 102}, "-123.45": {0x3d, 100, 78, 56, 102}} {
		if got, err := decodeNumber(raw); err != nil || got != want {
			t.Errorf("%x: %s %v, not %s", raw, got, err, want)
		}
	}
	d, s, big := 12, 3, 38
	zero := 0
	for want, c := range map[string]column{"decimal 12 3": {kind: "NUMBER", precision: &d, scale: &s}, "string": {kind: "NUMBER"}, "long": {kind: "NUMBER", precision: &d, scale: &zero}, "decimal 38 0": {kind: "NUMBER", precision: &big, scale: &zero}} {
		one, ok := c.describe()
		got := one.Type
		if one.Precision != nil {
			got += fmt.Sprintf(" %d %d", *one.Precision, *one.Scale)
		}
		if !ok || got != want {
			t.Errorf("got %s, not %s", got, want)
		}
	}
}

func TestKeysFromStoredBytes(t *testing.T) {
	for _, one := range []struct {
		kind string
		raw  []byte
		want string
	}{
		{"VARCHAR2", []byte("é"), "é"}, {"NVARCHAR2", []byte{0x65, 0xe5, 0xd8, 0x3d, 0xde, 0}, "日😀"},
		{"DATE", []byte{120, 126, 12, 24, 11, 16, 31}, "2026-12-24T10:15:30"},
		{"TIMESTAMP", []byte{120, 126, 12, 24, 11, 16, 31, 0x07, 0x5b, 0xcd, 0x15}, "2026-12-24T10:15:30.123456789"},
	} {
		if got, err := (column{kind: one.kind}).decode(one.raw, "AL32UTF8"); err != nil || got != one.want {
			t.Errorf("%s: %q %v", one.kind, got, err)
		}
	}
	if _, err := (column{kind: "VARCHAR2"}).decode([]byte{0xe9}, "WE8MSWIN1252"); err == nil {
		t.Error("bytes of another character set were guessed")
	}
}

func TestEmptyIsNotNull(t *testing.T) {
	cols := []column{{name: "L", kind: "CLOB"}, {name: "ID", kind: "NUMBER"}}
	if spot(cols, "ID") != 2 || len(readsOf(cols)) != 3 {
		t.Error("the columns are not where they belong")
	}
	if row, err := rowOf(cols, []any{nil, "0", "1"}); err != nil || row["L"] != "" || row["ID"] != "1" {
		t.Errorf("empty: %v %v", row, err)
	}
	if row, err := rowOf(cols, []any{nil, nil, "1"}); err != nil || row["L"] != nil {
		t.Errorf("null: %v %v", row, err)
	}
	if _, err := rowOf(cols, []any{nil, "5", "1"}); err == nil {
		t.Error("a lost large object became NULL")
	}
}

func TestQueriesUseTheWholeKey(t *testing.T) {
	q, args := pageQuery(sample(), []string{"1.5", "日"}, 77)
	want := ` FROM "S"."T" AS OF SCN 77 t WHERE t."ID" >= TO_NUMBER(:1) AND ((t."ID" > TO_NUMBER(:2)) OR (t."ID" = TO_NUMBER(:3) AND t."B" > UNISTR(:4))) ORDER BY t."ID", t."B" FETCH FIRST 5000 ROWS ONLY`
	if !strings.HasSuffix(q, want) || !slices.Equal(args, []any{"1.5", "1.5", "1.5", `\65E5`}) {
		t.Errorf("got  %s %v\nwant %s", q, args, want)
	}
	q = fetchQuery(sample(), 2)
	for _, part := range []string{"SELECT 1 N, TO_NUMBER(:3) K1, UNISTR(:4) K2 FROM DUAL", `ON t."ID" = k.K1 AND t."B" = k.K2`} {
		if !strings.Contains(q, part) {
			t.Errorf("%s is missing in %s", part, q)
		}
	}
	if strings.Contains(q, `"W"`) {
		t.Error("a virtual column is read")
	}
}

func TestPositionsKeepTheOrderOfTheLog(t *testing.T) {
	var last contract.Pos
	for _, l := range []line{{scn: 5, place: " 0x00000d.00002e1a.009c "}, {scn: 5, place: "0x00000d.00002e1a.0100"}, {scn: 5, place: "0x00000d.ffffffff.ffff"}} {
		pos, err := l.position()
		if err != nil || pos.Compare(last) <= 0 {
			t.Errorf("%v after %v: %v", pos, last, err)
		}
		last = pos
	}
	if safe(5).Compare(last) <= 0 || safe(5).Compare(contract.Pos{6, 0, 0}) >= 0 {
		t.Error("rows that are read again would not stand between two commits")
	}
	if m := moment(" 2026-12-24T10:15:30.120000000"); m != "2026-12-24T10:15:30.12" || moment("-4712-01-01T00:00:00") != "-4712-01-01T00:00:00" {
		t.Errorf("got %s", m)
	}
}
