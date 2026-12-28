package sqlserver

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
)

func at(text string) lsn {
	var l lsn
	if err := l.UnmarshalText([]byte(text)); err != nil {
		panic(err)
	}
	return l
}

func TestPositionsKeepTheOrderOfTheLog(t *testing.T) {
	a, b, c := at("0x0000002a000001f80003"), at("0x0000002a000001f900ff"), at("0x0000002a000001f90100")
	if b.next() != c || c.before() != b {
		t.Errorf("next is %x and before %x", b.next(), c.before())
	}
	list := [][3]uint64{a.pos(1), a.pos(2), a.safe(), a.pos(done + 1), b.pos(1), b.safe(), c.pos(1)}
	for i := 1; i < len(list); i++ {
		if a, b := list[i-1], list[i]; !(a[0] < b[0] || a[0] == b[0] && (a[1] < b[1] || a[1] == b[1] && a[2] < b[2])) {
			t.Errorf("position %d is not after the one before: %v, %v", i, a, b)
		}
	}
}

func TestStateSurvivesARestart(t *testing.T) {
	before := state{At: at("0x0000002a000001f900ff"), Tables: map[string]*progress{tableKey("dbo", "a"): {Object: 5, Instance: 6, Begin: at("0x00000001000000010001"), Phase: loading, After: []string{"é", "1.10"}, Rows: 7}}}
	raw, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	var after state
	if err := json.Unmarshal(raw, &after); err != nil {
		t.Fatal(err)
	}
	p := after.Tables[tableKey("dbo", "a")]
	if after.At != before.At || p == nil || p.Begin != before.Tables[tableKey("dbo", "a")].Begin || p.After[1] != "1.10" || p.Phase != loading {
		t.Errorf("%s came back as %+v", raw, after)
	}
	if json.Unmarshal([]byte(`{"at":"0x12"}`), &after) == nil {
		t.Error("a broken position was accepted")
	}
}

func TestSettleAfterARestart(t *testing.T) {
	now := at("0x00000009000000010001")
	for name, one := range map[string]struct {
		p      progress
		loaded bool
		phase  string
		after  int
		begin  lsn
	}{
		"goes on with the load":                  {progress{Phase: loading, After: []string{"5"}}, false, loading, 1, lsn{}},
		"the load had finished":                  {progress{Phase: loading, After: []string{"5"}}, true, "", 0, lsn{}},
		"then the second pass is still to come":  {progress{Phase: loading, Again: true, After: []string{"5"}}, true, again, 0, lsn{}},
		"another connection wants the table":     {progress{}, false, loading, 0, now},
		"the second pass is not lost by a third": {progress{Phase: again, After: []string{"5"}}, false, loading, 0, now},
		"nothing to do":                          {progress{}, true, "", 0, lsn{}},
	} {
		p := one.p
		p.settle(one.loaded, now)
		if p.Phase != one.phase || len(p.After) != one.after || p.Begin != one.begin {
			t.Errorf("%s: %+v", name, p)
		}
	}
	p := progress{Phase: again}
	p.settle(false, now)
	if p.finish(); p.Phase != again {
		t.Error("the second pass was forgotten")
	}
}

func TestCoveringNeverLeavesAHole(t *testing.T) {
	old, new := instance{id: 1, start: at("0x00000001000000000001")}, instance{id: 2, start: at("0x00000005000000000001")}
	both := &table{instances: []instance{new, old}}
	if in, until := both.covering(at("0x00000003000000000001")); in == nil || in.id != 1 || until != new.start {
		t.Errorf("got %v until %x", in, until)
	}
	if in, until := both.covering(new.start); in == nil || in.id != 2 || until != (lsn{}) {
		t.Errorf("got %v until %x", in, until)
	}
	if in, _ := (&table{instances: []instance{new}}).covering(at("0x00000003000000000001")); in != nil {
		t.Error("changes that are gone were not noticed")
	}
	if in, _ := (&table{instances: []instance{{id: 3}}}).covering(new.start); in != nil {
		t.Error("an instance without a start was used")
	}
}

func sample() *table {
	return &table{schema: "dbo", name: "t]x", keys: []string{"a", "b"}, unique: map[string]bool{"a": true, "b": true}, columns: []column{
		{name: "a", kind: "decimal", precision: 12, scale: 2}, {name: "b", kind: "varchar", length: 9, collation: "Latin1_General_CI_AS"}, {name: "v", kind: "int"}, {name: "calc", kind: "int", computed: true}}}
}

func TestChangeQueryReadsInTheOrderOfTheStatements(t *testing.T) {
	in := &instance{file: "dbo_t_CT", columns: map[string]int{"a": 6, "b": 7, "v": 8}}
	cols, _ := sample().copied(in)
	q := (&source{}).changeQuery(sample(), in, cols)
	if !strings.HasSuffix(q, "ORDER BY c.__$start_lsn, c.__$command_id, c.__$seqval, c.__$operation") {
		t.Error("the order is wrong: a statement that moves keys over each other would lose rows:", q)
	}
	for _, part := range []string{"fn_cdc_is_bit_set(1,", "fn_cdc_is_bit_set(2,"} {
		if !strings.Contains(q, part) {
			t.Error("the old row of a changed key is not read:", q)
		}
	}
	if strings.Contains(q, "fn_cdc_is_bit_set(3,") || strings.Contains(q, "calc") {
		t.Error("too much is read:", q)
	}
}

func TestPageQueryGoesOnAfterTheWholeKey(t *testing.T) {
	q, args := pageQuery(sample(), sample().columns[:3], []string{"1.10", "x"})
	a, b := "CONVERT(decimal(12,2), @p1)", "CONVERT(varchar(9), @p2 COLLATE Latin1_General_CI_AS)"
	want := " FROM [dbo].[t]]x] WHERE [a] >= " + a + " AND (([a] > " + a + ") OR ([a] = " + a + " AND [b] > " + b + ")) ORDER BY [a], [b]"
	if !strings.HasSuffix(q, want) || len(args) != 2 || args[0] != "1.10" {
		t.Errorf("got  %s %v\nwant %s", q, args, want)
	}
}

func TestAChangedKeyDeletesTheOldRow(t *testing.T) {
	row := map[string]any{"a": 1}
	if c, err := changeOf(old, row); err != nil || c.Op != "DELETE" || c.Key["a"] != 1 || c.Row != nil {
		t.Errorf("got %+v %v", c, err)
	}
	if c, err := changeOf(updated, row); err != nil || c.Op != "UPDATE" || c.Row["a"] != 1 {
		t.Errorf("got %+v %v", c, err)
	}
	if _, err := changeOf(9, row); err == nil {
		t.Error("an unknown operation was accepted")
	}
}

func TestValuesStayExact(t *testing.T) {
	zone := time.FixedZone("", 5*3600+1800)
	when := time.Date(2026, 12, 24, 10, 15, 30, 123456700, zone)
	for _, one := range []struct {
		in   any
		kind string
		want any
		key  string
	}{
		{[]byte("12345678901234567890123456789.0123456789"), "DECIMAL", "12345678901234567890123456789.0123456789", "12345678901234567890123456789.0123456789"},
		{[]byte("-922337203685477.5808"), "MONEY", "-922337203685477.5808", "-922337203685477.5808"},
		{int64(math.MaxInt64), "BIGINT", int64(math.MaxInt64), "9223372036854775807"},
		{when, "DATETIMEOFFSET", "2026-12-24T04:45:30.1234567Z", "2026-12-24T04:45:30.1234567Z"},
		{when, "DATETIME2", "2026-12-24T10:15:30.1234567", "2026-12-24T10:15:30.1234567"},
		{when, "DATE", "2026-12-24", "2026-12-24"},
		{when, "TIME", "10:15:30.1234567", "10:15:30.1234567"},
		{[]byte{0, 255}, "VARBINARY", "AP8=", "0x00ff"},
		{0.1, "FLOAT", 0.1, "0.1"},
	} {
		if got, err := value(one.in, one.kind); err != nil || got != one.want {
			t.Errorf("%s: got %v %v, not %v", one.kind, got, err, one.want)
		}
		if got, err := keyText(one.in, one.kind); err != nil || got != one.key {
			t.Errorf("key %s: got %v %v, not %v", one.kind, got, err, one.key)
		}
	}
	if _, err := value([]byte{1}, "NEWTYPE"); err == nil {
		t.Error("an unknown type was guessed")
	}
}

func TestSettingsAreNotLeaked(t *testing.T) {
	_, err := open(t.Context(), connect.Settings{"host": "h h", "database": "d", "username": "u", "password": "s3cret/@"})
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("got %v", err)
	}
}

func TestANamedInstanceNeedsAPortBehindATunnel(t *testing.T) {
	_, err := open(t.Context(), connect.Settings{"host": "db", "instance": "SALES", "database": "d", "username": "u", "password": "p", "ssh": true})
	if err == nil || !strings.Contains(err.Error(), "Enter the port of the instance") {
		t.Fatal(err)
	}
}
