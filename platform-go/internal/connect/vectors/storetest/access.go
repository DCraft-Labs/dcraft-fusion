package storetest

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
)

// Tables are the names that Run writes to.
var Tables = []string{"files", "rights", "issues", "comments", "access"}

// Items is a table of an app source.
func Items(name string) *connect.Target {
	return &connect.Target{Schema: Schema, Name: name, Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.String},
		{Name: "body", Type: connect.String}, {Name: "owner", Type: connect.String}}}
}

func Item(id, body string, ts int64) connect.Row {
	return connect.Row{Key: []any{id}, TS: At(ts), Pos: Pos(ts), Values: []any{id, body, "ann"}}
}

// Access is the table with the rights of an app source.
func Access() *connect.Target {
	return &connect.Target{Schema: Schema, Name: "access", Keys: []string{"item_table", "item_id"}, Columns: []connect.Column{
		{Name: "item_table", Type: connect.String}, {Name: "item_id", Type: connect.String}, {Name: "readers", Type: connect.List},
		{Name: "limited_to", Type: connect.List}, {Name: "state", Type: connect.String}, {Name: "note", Type: connect.String}}}
}

// Seen is one row of it. The lists are written with spaces between the names.
func Seen(table, item, readers, limited, state string, ts int64) connect.Row {
	list := func(names string) json.RawMessage {
		raw, _ := json.Marshal(append([]string{}, strings.Fields(names)...))
		return raw
	}
	return connect.Row{Key: []any{table, item}, TS: At(ts), Pos: Pos(ts), Values: []any{table, item, list(readers), list(limited), state, nil}}
}

// List reads the names in a field of a piece. empty is what the store writes for no names.
func List(v any, empty string) (out []string) {
	names, _ := v.([]any)
	for _, n := range names {
		if s, _ := n.(string); s != empty {
			out = append(out, s)
		}
	}
	return out
}

// runAccess is the scenario of an app source: two tables with documents and one with the rights
// of both.
func runAccess(t *testing.T, e *Embeds, open func() (connect.Destination, error), look func(table string) []Found) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	defer stop()
	d, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	issues, comments, rights := Items("issues"), Items("comments"), Access()
	expect := func(what string, embedded int, want ...string) {
		t.Helper()
		var got []string
		for _, table := range []string{"issues", "comments"} {
			for _, f := range look(table) {
				name, _, _ := strings.Cut(f.Text, " ")
				slices.Sort(f.Readers)
				slices.Sort(f.Limited)
				got = append(got, table+"/"+name+": "+strings.Join(f.Readers, " ")+" & "+strings.Join(f.Limited, " "))
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s:\n got  %q\n want %q", what, got, want)
		}
		if n := e.Texts(); n != embedded {
			t.Fatalf("%s: %d texts were embedded, not %d", what, n, embedded)
		}
	}
	apply := func(what string, table *connect.Target, rows ...connect.Row) {
		t.Helper()
		must(what, d.Apply(ctx, table, rows))
	}
	a, b, c := Paragraph("aaaa"), Paragraph("bbbb"), Paragraph("cccc")

	must("prepare", d.Prepare(ctx, issues))
	must("prepare", d.Prepare(ctx, comments))
	must("prepare rights", d.Prepare(ctx, rights))
	apply("an issue", issues, Item("1", a, 10))
	apply("a comment with the same id", comments, Item("1", b, 10))
	expect("no row with rights", 2, "issues/aaaa:  & ", "comments/bbbb:  & ")

	apply("rights", rights, Seen("issues", "1", "g/Sales u/Ann", "anyone", "known", 11), Seen("Comments", "1", "u/Ann", "role/lead g/Sales", "known", 11),
		Seen("issues", "2", "anyone", "g/Sales", "partly", 11), Seen("elsewhere", "1", "anyone", "anyone", "known", 11))
	expect("each table has its own rights, letter by letter", 0, "issues/aaaa: g/Sales u/Ann & anyone", "comments/bbbb: u/Ann & g/Sales role/lead")
	apply("an issue after its rights", issues, Item("2", c, 12))
	expect("it takes both lists along", 1, "issues/aaaa: g/Sales u/Ann & anyone", "comments/bbbb: u/Ann & g/Sales role/lead", "issues/cccc: anyone & g/Sales")

	apply("shorter lists", rights, Seen("issues", "1", "u/Ann", "anyone", "known", 13), Seen("comments", "1", "u/Ann", "role/lead", "known", 13))
	apply("older rights", rights, Seen("issues", "1", "g/Sales u/Ann", "anyone", "known", 11))
	expect("rights that were taken away", 0, "issues/aaaa: u/Ann & anyone", "comments/bbbb: u/Ann & role/lead", "issues/cccc: anyone & g/Sales")
	apply("rights that are not known", rights, Seen("issues", "1", "u/Ann", "anyone", "unknown", 14), Seen("comments", "1", "u/Ann", "", "known", 14))
	expect("not known, and an empty second list", 0, "issues/aaaa:  & ", "comments/bbbb:  & ", "issues/cccc: anyone & g/Sales")

	_ = d.Close()
	d, err = open()
	must("open again", err)
	apply("rights after a restart", rights, Seen("issues", "1", "u/Ann u/Bob", "anyone", "known", 15), Seen("comments", "1", "u/Bob u/Ann", "u/Ann", "known", 15),
		connect.Row{Key: []any{"issues", "2"}, Delete: true, TS: At(15), Pos: Pos(15)})
	apply("older than the deletion", rights, Seen("issues", "2", "anyone", "anyone", "known", 14))
	expect("after a restart", 0, "issues/aaaa: u/Ann u/Bob & anyone", "comments/bbbb: u/Ann u/Bob & u/Ann", "issues/cccc:  & ")

	eraser := d.(connect.Eraser)
	n, err := eraser.Erase(ctx, rights, "readers", []string{" U/ANN"})
	if err != nil || n != 2 {
		t.Fatalf("erasing: %d rows, %v", n, err)
	}
	expect("erased from both lists", 0, "issues/aaaa: u/Bob & anyone", "comments/bbbb:  & ", "issues/cccc:  & ")
	must("empty the rights", d.Truncate(ctx, rights))
	expect("without rights", 0, "issues/aaaa:  & ", "comments/bbbb:  & ", "issues/cccc:  & ")
	apply("rights again", rights, Seen("comments", "1", "u/Bob", "anyone", "known", 16))
	expect("again", 0, "issues/aaaa:  & ", "comments/bbbb: u/Bob & anyone", "issues/cccc:  & ")
	must("empty the issues", d.Truncate(ctx, issues))
	apply("delete the comment", comments, connect.Row{Key: []any{"1"}, Delete: true, TS: At(17), Pos: Pos(17)})
	expect("nothing left", 0)

	apply("before the reload", issues, Item("1", a, 20), Item("2", b, 20))
	apply("before the reload", rights, Seen("issues", "1", "u/Ann", "anyone", "known", 20), Seen("issues", "2", "u/Ann", "anyone", "known", 25))
	apply("before the reload", rights, Seen("issues", "3", "u/Ann", "anyone", "known", 20))
	expect("before the reload", 2, "issues/aaaa: u/Ann & anyone", "issues/bbbb: u/Ann & anyone")
	names := &connect.Target{Schema: rights.Schema, Name: rights.Name, Keys: rights.Keys}
	rights.Mark, err = d.(connect.Reloader).StartReload(ctx, names, "r1")
	must("start of a reload", err)
	apply("reload", rights, Seen("issues", "2", "u/Bob", "anyone", "known", 21)) // older than what is there
	for _, want := range []int64{3, 0} {                                         // one is of a deleted comment
		if n, err := d.(connect.Reloader).EndReload(ctx, names, rights.Mark, true); err != nil || n != want {
			t.Fatalf("the end of the reload: %d removed, %v", n, err)
		}
	}
	expect("rights that did not come again", 0, "issues/aaaa:  & ", "issues/bbbb: u/Ann & anyone")
}
