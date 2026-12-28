package connect

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func chosen(t *testing.T, text string) *choice {
	t.Helper()
	var c choice
	if err := json.Unmarshal([]byte(text), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

var peopleTable = Table{Schema: "s", Name: "people", Keys: []string{"id"}, Columns: []Column{
	{Name: "id", Type: Long}, {Name: "mail", Type: String}, {Name: "ssn", Type: String}}}

func TestChosenColumns(t *testing.T) {
	c := chosen(t, `{"columns": ["id", "mail"], "renames": {"mail": "email"}, "emptied": [{"name": "ssn", "type": "string"}, {"name": "mail", "type": "string"}]}`)
	cols, err := c.columns(peopleTable, peopleTable.Keys)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, col := range cols {
		names = append(names, col.Name)
	}
	if got := strings.Join(names, " "); got != "id email ssn mail" || !cols[2].Nullable {
		t.Fatalf("columns are %s", got)
	}
	e, err := eventOf(Change{Op: "UPDATE", Row: map[string]any{"id": 1, "mail": "a@b", "ssn": "secret", "later": 5}}, peopleTable.Keys, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(e.After); got != `{"email":"a@b","id":1,"mail":null,"ssn":null}` {
		t.Fatalf("the row is %s", got)
	}
	for _, wrong := range []string{`{"columns": ["mail"]}`, `{"renames": {"id": "key"}}`, `{"renames": {"mail": "SSN"}}`} {
		if _, err := chosen(t, wrong).columns(peopleTable, peopleTable.Keys); !isFatal(err) {
			t.Errorf("%s was accepted: %v", wrong, err)
		}
	}
}

func TestReloadOfOneTable(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t", "a u", "b t")
	b.done(f, "t")
	b.done(f, "u")
	b.save(f)
	b.rdb.FlushDB(context.Background())
	a := f.a
	a.Tables[0].Routes[0].Reload = "one"
	start := func() *Feed {
		a.State, a.Epoch = b.state, b.epoch
		f, err := newFeed(b.cp, b.rdb, a, func() {})
		b.ok(err)
		b.ok(f.Schema(context.Background(), Table{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}}}))
		return f
	}
	f = start()
	if f.isLoaded(f.a.Tables[0]) || !f.isLoaded(f.a.Tables[1]) || !f.saved.Loaded[loadedKey(f.a.Tables[0], f.a.Tables[0].Routes[1])] {
		t.Fatal("only this table of this connection must be loaded again")
	}
	b.done(f, "t")
	b.save(f)
	if f = start(); !f.isLoaded(f.a.Tables[0]) {
		t.Fatal("one request must load the table once")
	}
	b.got("a", "begin(t,true,2) complete")
	b.got("b", "")
}
