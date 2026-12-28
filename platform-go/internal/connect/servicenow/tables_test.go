package servicenow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
	"dcraft/platform/internal/contract"
)

const itsm = `[{"table":"incident","columns":["short_description","active","assigned_to"],"people":["caller_id","assigned_to"],"groups":["assignment_group"],"roles":["itil"]}]`

func (s *site) incident(id string, row M) {
	one := M{"short_description": "About " + id, "work_notes": "internal", "active": "true", "sys_domain": "global", "caller_id": "", "assigned_to": "",
		"assignment_group": "", "secret": "enc"}
	for k, v := range row {
		one[k] = v
	}
	s.put("incident", id, one)
}

func TestTableWithoutRule(t *testing.T) {
	s := newSite(t)
	s.incident("i", M{"caller_id": "ann"})
	g := s.source(connect.Settings{"knowledge": false, "tables": "incident"})
	tables, err := g.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, c := range tables[2].Columns {
		names = append(names, c.Name)
	}
	if got := strings.Join(names, " "); got != "sys_id active assigned_to dv_assigned_to assignment_group dv_assignment_group caller_id dv_caller_id short_description sys_domain dv_sys_domain sys_updated_on work_notes" {
		t.Errorf("columns: %s", got)
	}
	f := apptest.New(t, schema, "access", "principals", "incident")
	run(f, g, func() bool { return f.Row("incident", "i") != nil && f.Len("principals") > 0 })
	expect(t, f, "incident", map[string]string{"i": ""})
	may, row := f.Row("access", "incident", "i"), f.Row("incident", "i")
	if may["state"] != "unknown" || !strings.Contains(may["note"].(string), "Enter a rule") {
		t.Errorf("access: %v", may)
	}
	if row["work_notes"] != "shown internal" || row["dv_caller_id"] != "shown ann" || row["caller_id"] != "ann" || row["secret"] != nil {
		t.Errorf("row: %v", row)
	}
}

func TestTableWithRule(t *testing.T) {
	s := newSite(t)
	s.incident("caller", M{"caller_id": "ann"})
	s.incident("group", M{"assignment_group": "g"})
	s.incident("nobody", nil)
	s.incident("domain", M{"caller_id": "ann", "sys_domain": "acme"})
	s.incident("left", M{"caller_id": "eve", "assigned_to": "dan"})
	set := connect.Settings{"knowledge": false, "tables": "incident", "rules": itsm}
	f, g := apptest.New(t, schema, "access", "principals", "incident"), s.source(set)
	if err := g.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	run(f, g, sees(f, "incident", "group", "ann cat"))
	expect(t, f, "incident", map[string]string{"caller": "ann cat", "nobody": "cat", "domain": "", "left": "cat"})
	if may := f.Row("access", "incident", "caller"); may["state"] != "partly" || may["note"] != ownRule {
		t.Errorf("access: %v", may)
	}
	if row := f.Row("incident", "caller"); row["work_notes"] != nil || row["caller_id"] != nil || row["short_description"] != "About caller" {
		t.Errorf("more than the named columns: %v", row)
	}
	step := 0
	run(f, g, func() bool {
		switch {
		case step == 0:
			s.remove("sys_user_grmember", "g-ann")
			s.remove("sys_user_has_role", "itil-cat")
			step++
		case step == 1 && who(f, "incident", "group") == "" && who(f, "incident", "caller") == "ann":
			s.put("incident", "caller", M{"caller_id": "bob"})
			s.remove("incident", "left")
			step++
		case step == 2:
			return who(f, "incident", "caller") == "bob" && f.Row("incident", "left") == nil && f.Row("access", "incident", "left") == nil
		}
		return false
	})
	// Fewer columns: what was copied before must go, also from rows that did not change.
	set["rules"] = `[{"table":"incident","columns":["active"],"people":["caller_id"]}]`
	run(f, s.source(set), func() bool {
		return f.Len("incident") == 4 && f.Row("incident", "caller")["short_description"] == nil && f.Row("incident", "caller")["active"] != nil
	})
	// Fewer people.
	set["rules"] = `[{"table":"incident","columns":["active"],"people":["assigned_to"]}]`
	run(f, s.source(set), sees(f, "incident", "caller", ""))
	// No rule any more.
	delete(set, "rules")
	run(f, s.source(set), func() bool {
		may := f.Row("access", "incident", "caller")
		return may != nil && may["state"] == "unknown"
	})
}

func TestWrongRules(t *testing.T) {
	s := newSite(t)
	for name, rule := range map[string]string{
		"not a person": `[{"table":"incident","columns":["active"],"people":["short_description"]}]`,
		"not a group":  `[{"table":"incident","columns":["active"],"groups":["caller_id"]}]`,
		"no column":    `[{"table":"incident","columns":["colour"],"roles":["itil"]}]`,
		"a password":   `[{"table":"incident","columns":["secret"],"roles":["itil"]}]`,
	} {
		if err := s.source(connect.Settings{"tables": "incident", "rules": rule}).Check(context.Background()); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := s.source(connect.Settings{"tables": "no_such_table"}).Check(context.Background()); err == nil {
		t.Error("a table that does not exist was accepted")
	}
}

// A table with too many rows to remember takes its deletes from the list of deletes.
func TestLargeTable(t *testing.T) {
	s := newSite(t)
	for _, id := range []string{"a", "b", "c"} {
		s.incident(id, M{"caller_id": "ann"})
	}
	set := connect.Settings{"knowledge": false, "tables": "incident", "rules": itsm}
	g := s.source(set)
	g.most = 2
	f := apptest.New(t, schema, "access", "principals", "incident")
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := g.read(ctx, f); err == nil || !strings.Contains(err.Error(), "Audit") {
		t.Fatalf("deletes would go unnoticed: %v", err)
	}
	s.put("sys_dictionary", "incident", M{"audit": "true"})
	f = apptest.New(t, schema, "access", "principals", "incident")
	run(f, g, func() bool { return f.Len("incident") == 3 && who(f, "incident", "a") == "ann cat" })
	s.remove("incident", "b") // while it does not run
	s.put("sys_audit_delete", "d1", M{"tablename": "incident", "documentkey": "b", "sys_created_on": time.Now().UTC().Format(time.DateTime)})
	s.put("sys_audit_delete", "d2", M{"tablename": "incident", "documentkey": "c", "sys_created_on": time.Now().UTC().Format(time.DateTime)}) // brought back
	g = s.source(set)
	g.most = 2
	run(f, g, func() bool { return f.Row("incident", "b") == nil && f.Row("access", "incident", "b") == nil })
	if f.Row("incident", "c") == nil || who(f, "incident", "c") != "ann cat" {
		t.Error("a row that exists was deleted")
	}
}

// A table that is chosen later gets its rights, though the table of rights is loaded.
func TestOneMoreTable(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	s.article("a", "b", nil)
	s.file("f", "a", "inside")
	s.incident("i", nil)
	f := apptest.New(t, schema, "access", "principals", articlesTable)
	run(f, s.source(nil), sees(f, articlesTable, "a", "ann bob cat"))
	f.Add(schema, filesTable)
	f.Add(schema, "incident")
	run(f, s.source(connect.Settings{"tables": "incident"}), func() bool {
		return f.Row(filesTable, "f")["text"] == "inside" && who(f, filesTable, "f") == "ann bob cat" && f.Row("incident", "i") != nil && f.Row("access", "incident", "i") != nil
	})
}

// A stop in the middle of the first load goes on where it was.
func TestStopInTheFirstLoad(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	s.article("a", "b", nil)
	s.article("z", "b", nil)
	s.do(func() { s.hidden["incident/i"] = true })
	s.incident("i", nil)
	set := connect.Settings{"tables": "incident"}
	f := apptest.New(t, schema, append([]string{"incident"}, everything...)...)
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	g := s.source(set)
	g.poll = time.Hour
	if err := g.read(ctx, f); err == nil || f.Len(articlesTable) != 2 {
		t.Fatalf("it should stop after the articles: %v", err)
	}
	s.remove(knowledge, "a")
	s.put(knowledge, "z", M{"workflow_state": "retired"})
	s.do(func() { delete(s.hidden, "incident/i") })
	run(f, s.source(set), func() bool {
		return f.Row("incident", "i") != nil && f.Row(articlesTable, "a") == nil && f.Row("access", articlesTable, "a") == nil && sees(f, articlesTable, "z", "")()
	})
}

// breaking stops the source right after content of a table arrived, before the state is stored.
type breaking struct {
	*apptest.Feed
	table string
}

var errBreak = errors.New("the power went out")

func (b *breaking) Load(ctx context.Context, schema, name string, at contract.Pos, rows []connect.Change) error {
	if err := b.Feed.Load(ctx, schema, name, at, rows); err != nil || name != b.table {
		return err
	}
	return errBreak
}

func (b *breaking) Rows(ctx context.Context, schema, name string, rows []connect.Change) error {
	if err := b.Feed.Rows(ctx, schema, name, rows); err != nil || name != b.table {
		return err
	}
	return errBreak
}

// A row that arrived just before a sudden stop, and is deleted before the next start, must go.
func TestSuddenStop(t *testing.T) {
	for _, table := range []string{articlesTable, filesTable, "incident"} {
		s := newSite(t)
		s.open("false")
		s.base("b", nil)
		fill := func(id string) {
			s.article(id, "b", nil)
			s.file("f"+id, id, "inside")
			s.incident("i"+id, nil)
		}
		remove := func(id string) {
			s.remove(knowledge, id)
			s.remove(attached, "f"+id)
			s.remove("incident", "i"+id)
		}
		empty := func(f *apptest.Feed) func() bool {
			return func() bool { return f.Len(articlesTable)+f.Len(filesTable)+f.Len("incident")+f.Len("access") == 0 }
		}
		set := connect.Settings{"tables": "incident"}
		f := apptest.New(t, schema, append([]string{"incident"}, everything...)...)
		crash := func() {
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if err := s.source(set).read(ctx, &breaking{f, table}); !errors.Is(err, errBreak) {
				t.Fatalf("%s: %v", table, err)
			}
		}
		fill("a") // in the first load
		crash()
		remove("a")
		run(f, s.source(set), empty(f))
		fill("n") // as a change
		crash()
		remove("n")
		run(f, s.source(set), empty(f))
		fill("m") // and nothing is lost when it is still there
		crash()
		run(f, s.source(set), func() bool {
			return f.Row(articlesTable, "m") != nil && f.Row(filesTable, "fm")["text"] == "inside" && f.Row("incident", "im") != nil && who(f, filesTable, "fm") == "ann bob cat"
		})
	}
}

// The list of a table is read in memory first. A look for changes in between must store it before
// it sends a row.
func TestSuddenStopWhileListing(t *testing.T) {
	s := newSite(t)
	s.incident("a", nil)
	g := s.source(connect.Settings{"knowledge": false, "tables": "incident"})
	f := apptest.New(t, schema, "access", "incident")
	r := &reader{g: g, out: appkit.NewOut(f, schema), seen: map[string]map[string]string{}, sums: map[string]uint64{}, crowd: &appkit.Crowd{}}
	r.st.fill()
	ctx := context.Background()
	tables, err := g.prepare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r.tables = tables
	for _, l := range []connect.Table{appkit.AccessLayout(schema), tables[0].layout()} {
		if err := f.Schema(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	r.out.StartLoad(contract.Pos{})
	r.st.Load = &loading{}
	if err := r.list(ctx, tables[0]); err != nil {
		t.Fatal(err)
	}
	var stored state
	if _, err := f.State(&stored); err != nil || f.Row("incident", "a") == nil || stored.Known["incident"] == nil || !stored.Known["incident"].Has("a") {
		t.Errorf("the row was sent, but is not remembered: %v", err)
	}
}

// With a large state new rows wait until it is stored again. Changes and rights do not.
func TestNewRowsWait(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	s.article("a", "b", nil)
	f, g := apptest.New(t, schema, everything...), s.source(nil)
	g.often = 1
	step, at := 0, time.Time{}
	run(f, g, func() bool {
		switch {
		case step == 0 && who(f, articlesTable, "a") != "" && f.Row(articlesTable, "a") != nil:
			step, at = -1, time.Now() // the comparison after the start stores the state in any case
		case step == -1 && time.Since(at) > 200*time.Millisecond:
			s.article("n", "b", nil)
			s.file("f", "a", "inside")
			step, at = 1, time.Now()
		case step == 1 && time.Since(at) > 200*time.Millisecond:
			s.put(knowledge, "a", M{"workflow_state": "retired"})
			step = 2
		case step == 2:
			return who(f, articlesTable, "a") == ""
		}
		return false
	})
	if f.Row(articlesTable, "n") != nil || f.Row(filesTable, "f") != nil {
		t.Error("a row was sent before it was remembered")
	}
	g.often = 20_000
	run(f, g, func() bool { return f.Row(articlesTable, "n") != nil && f.Row(filesTable, "f")["text"] == "inside" })
}
