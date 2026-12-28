// Package trial checks a warehouse destination against a real system. The tests of the destinations
// use it, so that all of them keep the same promises.
package trial

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
)

// Read gives the rows people see, as text per column and by the text of the id. NULL is "NULL".
type Read func(t *testing.T, target *connect.Target) map[string]map[string]string

func num(n int) *int { return &n }

// Target is the table of the trial.
func Target(schema, name string) *connect.Target {
	return &connect.Target{Schema: schema, Name: name, Keys: []string{"id", "Part `x"}, Columns: []connect.Column{
		{Name: "id", Type: connect.Long}, {Name: "Part `x", Type: connect.String},
		{Name: "ok", Type: connect.Boolean}, {Name: "small", Type: connect.Int}, {Name: "f", Type: connect.Float}, {Name: "d", Type: connect.Double},
		{Name: "price", Type: connect.Decimal, Precision: num(12), Scale: num(2)}, {Name: "big", Type: connect.Decimal, Precision: num(38), Scale: num(10)},
		{Name: "day", Type: connect.Date}, {Name: "at", Type: connect.Timestamp}, {Name: "atz", Type: connect.Timestamptz}, {Name: "clock", Type: connect.Time},
		{Name: "mail", Type: connect.String}, {Name: "raw", Type: connect.Binary}, {Name: "doc", Type: connect.Struct}, {Name: "list", Type: connect.List},
		{Name: connect.Misfits, Type: connect.String}}}
}

// Row is a row of that table.
func Row(id int, mail string) connect.Row {
	at := time.Date(2026, 12, 24, 10, 15, 30, 123456000, time.UTC)
	return connect.Row{Key: []any{int64(id), "a'\\b"}, TS: 1, Values: []any{int64(id), "a'\\b", true, int64(-7), 1.5, 0.1, "-19.90", "1234567890123456789012345678.0123456789",
		at.Truncate(24 * time.Hour), at, at, "10:15:30.5", mail, []byte{0, 255, 10}, json.RawMessage(`{"a":{"b":[1,"ü\n"]}}`), json.RawMessage(`[1,2]`), nil}}
}

func Gone(id int) connect.Row { return connect.Row{Key: []any{int64(id), "a'\\b"}, Delete: true} }

func mails(rows map[string]map[string]string) map[string]string {
	out := map[string]string{}
	for id, r := range rows {
		out[id] = r["mail"]
	}
	return out
}

// Run checks repeats, order, deletes, new columns, a restart and emptying. open must give a new
// connection to the same system every time.
func Run(t *testing.T, open func() connect.Destination, schema, name string, read Read, want map[string]string) {
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Minute)
	defer stop()
	dest, target := open(), Target(schema, name)
	defer func() { _ = dest.Close() }()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	see := func(what string, want map[string]string) {
		t.Helper()
		if got := mails(read(t, target)); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: there is %v, wanted %v", what, got, want)
		}
	}
	must("check", dest.Check(ctx))
	must("prepare", dest.Prepare(ctx, target))
	must("prepare again", dest.Prepare(ctx, target))
	see("a new table", map[string]string{})

	first := []connect.Row{Row(1, "one"), Row(2, "two"), Row(3, "three")}
	must("first batch", dest.Apply(ctx, target, first))
	for column, text := range want {
		if got := read(t, target)["1"][column]; got != text {
			t.Errorf("the column %s holds %q, wanted %q", column, got, text)
		}
	}
	must("the same batch again", dest.Apply(ctx, target, first))
	see("the same batch again", map[string]string{"1": "one", "2": "two", "3": "three"})

	second := []connect.Row{Row(1, "ONE"), Gone(2), Row(4, "four"), Gone(99)}
	must("second batch", dest.Apply(ctx, target, second))
	see("second batch", map[string]string{"1": "ONE", "3": "three", "4": "four"})

	must("close", dest.Close()) // a restart after a batch that was stored but not acknowledged
	dest = open()
	must("prepare after a restart", dest.Prepare(ctx, target))
	must("second batch after a restart", dest.Apply(ctx, target, second))
	see("second batch after a restart", map[string]string{"1": "ONE", "3": "three", "4": "four"})
	must("a deleted key comes back", dest.Apply(ctx, target, []connect.Row{Row(2, "two again"), Gone(1)}))
	see("a deleted key comes back", map[string]string{"2": "two again", "3": "three", "4": "four"})

	target.Columns = append(target.Columns, connect.Column{Name: "extra", Type: connect.Int})
	must("a new column", dest.Prepare(ctx, target))
	wide := Row(5, "five")
	wide.Values = append(wide.Values, int64(55))
	must("a row with the new column", dest.Apply(ctx, target, []connect.Row{wide}))
	rows := read(t, target)
	if rows["5"]["extra"] != "55" || rows["3"]["extra"] != "NULL" || len(rows) != 4 {
		t.Fatalf("after a new column there is %v", rows)
	}
	odd := Row(6, "six") // a price that does not fit its column
	odd.Values = append(odd.Values, nil)
	odd.Values[6] = "123456789012.00"
	must("a value that does not fit", dest.Apply(ctx, target, []connect.Row{odd}))
	if r := read(t, target)["6"]; r["price"] != "NULL" || r[connect.Misfits] != `{"price":"123456789012.00"}` {
		t.Fatalf("a value that does not fit gives %v", r)
	}

	if eraser, ok := dest.(connect.Eraser); ok {
		again := Row(7, " Five ") // the same person, in another letter case
		again.Values = append(again.Values, nil)
		must("the same person again", dest.Apply(ctx, target, []connect.Row{again}))
		n, err := eraser.Erase(ctx, target, "MAIL", []string{"FIVE", "nobody"})
		must("erase", err)
		if l, ok := dest.(connect.Lister); ok {
			var left []string
			must("list", l.Values(ctx, target, "Mail", func(v string) error { left = append(left, v); return nil }))
			for _, v := range []string{"four", "six", "three", "two again"} {
				if !slices.Contains(left, v) {
					t.Errorf("%q is stored, but not in the list %q", v, left)
				}
			}
			if slices.ContainsFunc(left, func(v string) bool { return strings.EqualFold(strings.TrimSpace(v), "five") }) {
				t.Errorf("the erased person is still in the list %q", left)
			}
			stop := errors.New("stop")
			if err := l.Values(ctx, target, "mail", func(string) error { return stop }); !errors.Is(err, stop) {
				t.Errorf("listing did not stop: %v", err)
			}
		}
		if n != 2 {
			t.Errorf("%d rows were erased, wanted 2", n)
		}
		see("erase", map[string]string{"2": "two again", "3": "three", "4": "four", "6": "six"})
		if _, err = eraser.Erase(ctx, target, "nothing", []string{"x"}); err == nil {
			t.Error("erasing by a column that does not exist must be an error")
		}
	}

	var many []connect.Row
	expect := map[string]string{"2": "two again", "3": "three", "4": "four", "6": "six"}
	for i := 100; i < 2100; i++ {
		r := Row(i, fmt.Sprint("m", i))
		r.Values = append(r.Values, int64(i))
		many, expect[fmt.Sprint(i)] = append(many, r), fmt.Sprint("m", i)
	}
	must("a large batch", dest.Apply(ctx, target, many))
	see("a large batch", expect)
	reload(ctx, t, func() connect.Reloader {
		must("close", dest.Close())
		dest = open()
		return dest.(connect.Reloader)
	}, schema, name, target, expect, see)

	other := *target
	other.Columns = append([]connect.Column(nil), target.Columns...)
	other.Columns[3].Type = connect.String
	if err := dest.Prepare(ctx, &other); err == nil {
		t.Error("a column that changed its type must be an error")
	}
	must("empty", dest.Truncate(ctx, target))
	see("empty", map[string]string{})
	must("the first batch once more", dest.Apply(ctx, target, []connect.Row{wide}))
	see("after emptying", map[string]string{"5": "five"})
}
