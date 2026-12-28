package outside

// Against real databases. Each is a JSON object in the environment, as the control plane would send it:
//   LIVE_ERASE_POSTGRES='{"login": {"engine": "postgres", "host": …}}'      also LIVE_ERASE_MYSQL
//   LIVE_ERASE_SQLSERVER='{"settings": {"host": …}}'                        also LIVE_ERASE_ORACLE
//   LIVE_ERASE_MONGODB='{"login": {…}}'
// The account must also be allowed to create tables here, which the product itself never does.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"dcraft/platform/internal/connect"
)

func livePlace(t *testing.T, kind string) *place {
	raw := os.Getenv("LIVE_ERASE_" + strings.ToUpper(kind))
	if raw == "" {
		t.Skip("LIVE_ERASE_" + strings.ToUpper(kind) + " is not set")
	}
	p := &place{Way: "database", Kind: kind, Settings: connect.Settings{}}
	if err := json.Unmarshal([]byte(raw), p); err != nil {
		t.Fatal(err)
	}
	return p
}

type types struct{ text, uuid, bytes, tail string }

func TestLiveDatabases(t *testing.T) {
	for kind, c := range map[string]types{
		"postgres":  {text: "varchar(80)", uuid: "uuid", bytes: "bytea"},
		"mysql":     {text: "varchar(80)", uuid: "char(36)", bytes: "varbinary(80)"},
		"sqlserver": {text: "varchar(80)", uuid: "uniqueidentifier", bytes: "varbinary(80)"},
		"oracle":    {text: "varchar2(80)", uuid: "varchar2(36)", bytes: "raw(80)"},
	} {
		t.Run(kind, func(t *testing.T) { liveSQL(t, livePlace(t, kind), c) })
	}
}

func liveSQL(t *testing.T, p *place, c types) {
	ctx := context.Background()
	opened := func(items ...item) *sqlSystem {
		p.Items = items
		s, err := open(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s.(*sqlSystem)
	}
	admin := opened()
	up := func(name string) string { // Oracle writes names without quotes in capital letters
		if p.Kind == "oracle" {
			return strings.ToUpper(name)
		}
		return name
	}
	run := func(q string) {
		t.Helper()
		if _, err := admin.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, name := range []string{"er_lines", "er_orders", "er_tickets", "er_notes", "er_bills", "er_kinds", "er_people"} {
		_, _ = admin.db.ExecContext(ctx, "DROP TABLE "+name)
	}
	action := " ON DELETE CASCADE"
	run("CREATE TABLE er_people (id int NOT NULL PRIMARY KEY, mail " + c.text + ", boss int, CONSTRAINT er_boss FOREIGN KEY (boss) REFERENCES er_people (id))")
	run("CREATE TABLE er_orders (id int NOT NULL PRIMARY KEY, person int, mail " + c.text + ", CONSTRAINT er_o FOREIGN KEY (person) REFERENCES er_people (id))")
	run("CREATE TABLE er_lines (id int NOT NULL PRIMARY KEY, ord int, CONSTRAINT er_l FOREIGN KEY (ord) REFERENCES er_orders (id)" + action + ")")
	run("CREATE TABLE er_tickets (id int NOT NULL PRIMARY KEY, person int, CONSTRAINT er_t FOREIGN KEY (person) REFERENCES er_people (id)" + action + ")")
	run("CREATE TABLE er_notes (id int NOT NULL PRIMARY KEY, person int, CONSTRAINT er_n FOREIGN KEY (person) REFERENCES er_people (id) ON DELETE SET NULL)")
	run("CREATE TABLE er_bills (id int NOT NULL PRIMARY KEY, person int, CONSTRAINT er_b FOREIGN KEY (person) REFERENCES er_people (id))")
	run("CREATE TABLE er_kinds (id int NOT NULL PRIMARY KEY, n decimal(10,2), u " + c.uuid + ", b " + c.bytes + ")")
	for i, mail := range []string{"zoe@example.test", " Zoë@Example.test ", "ben@example.test"} {
		run(strings.NewReplacer("#", string(rune('1'+i)), "@@", map[bool]string{true: "N"}[p.Kind == "sqlserver"]+"'"+mail+"'").Replace("INSERT INTO er_people (id, mail) VALUES (#, @@)"))
		run(strings.NewReplacer("#", string(rune('1'+i))).Replace("INSERT INTO er_orders (id, person) VALUES (#, #)"))
		run(strings.NewReplacer("#", string(rune('1'+i))).Replace("INSERT INTO er_lines (id, ord) VALUES (#, #)"))
		run(strings.NewReplacer("#", string(rune('1'+i))).Replace("INSERT INTO er_tickets (id, person) VALUES (#, #)"))
		run(strings.NewReplacer("#", string(rune('1'+i))).Replace("INSERT INTO er_notes (id, person) VALUES (#, #)"))
	}
	run("INSERT INTO er_orders (id, person, mail) VALUES (9, 3, 'zoë@example.test')") // for somebody else, but about the person
	run("INSERT INTO er_bills (id, person) VALUES (1, 2)")
	left := func(table string) (n int) {
		t.Helper()
		if err := admin.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	people, orders := item{Name: up("er_people"), Column: "mail"}, item{Name: up("er_orders"), Column: "mail"}
	who := somebody(t, "ZOË@example.test")

	// The bill and the orders forbid it.
	s := opened(people)
	if _, err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := s.Look(ctx, who)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(r.Blocked), "er_bills") || !strings.Contains(strings.ToLower(r.Blocked), "er_orders") || find(r, "er_people", "column").Rows != 1 {
		t.Fatalf("%+v", r)
	}
	p.Approved = rowsOf(r)
	if r, err = s.Erase(ctx, who); err != nil || r.Blocked == "" || left("er_people") != 3 {
		t.Fatalf("a foreign key was not respected: %+v %v", r, err)
	}

	// Orders have a column of their own and point to people; bills are found by the foreign key alone.
	s = opened(people, orders, item{Name: up("er_bills")})
	r, err = s.Look(ctx, who)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(r.Blocked), "er_orders") { // order 2 belongs to the person, but its own column is empty
		t.Fatalf("%+v", r)
	}
	s = opened(people, item{Name: up("er_orders")}, item{Name: up("er_bills")})
	r, err = s.Look(ctx, who)
	if err != nil || r.Blocked != "" {
		t.Fatalf("%+v %v", r, err)
	}
	for _, want := range []struct {
		table, how, effect string
	}{{"er_people", "column", "delete"}, {"er_orders", "er_o", "delete"}, {"er_lines", "er_l", "cascade"}, {"er_tickets", "er_t", "cascade"}, {"er_notes", "er_n", "clear"}, {"er_bills", "er_b", "delete"}} {
		if got := find(r, want.table, want.how); got.Rows != 1 || got.Effect != want.effect {
			t.Errorf("%s: %+v", want.table, got)
		}
	}
	p.Approved = rowsOf(r)
	run("INSERT INTO er_bills (id, person) VALUES (2, 2)")
	if r, err = s.Erase(ctx, who); err != nil || !strings.Contains(r.Blocked, "2 instead of 1") || left("er_bills") != 2 {
		t.Fatalf("more rows than approved: %+v %v", r, err)
	}
	run("DELETE FROM er_bills WHERE id = 2")
	if r, err = s.Erase(ctx, who); err != nil || r.Blocked != "" {
		t.Fatalf("%+v %v", r, err)
	}
	for table, want := range map[string]int{"er_people": 2, "er_orders": 3, "er_lines": 2, "er_tickets": 2, "er_notes": 3, "er_bills": 0} {
		if n := left(table); n != want {
			t.Errorf("%s has %d rows, want %d", table, n, want)
		}
	}
	if r, err = opened(people, item{Name: up("er_orders")}, item{Name: up("er_bills")}).Look(ctx, who); err != nil || r.Left != 0 {
		t.Fatalf("%+v %v", r, err)
	}

	// Numbers, UUIDs and bytes.
	const id = "8c2f1a5e-0d5c-4c39-9d4b-3f5e6a7b8c9d"
	raw := map[string]string{"postgres": `'\x8c2f1a5e0d5c4c399d4b3f5e6a7b8c9d'`, "mysql": "x'8c2f1a5e0d5c4c399d4b3f5e6a7b8c9d'", "sqlserver": "0x8c2f1a5e0d5c4c399d4b3f5e6a7b8c9d", "oracle": "HEXTORAW('8c2f1a5e0d5c4c399d4b3f5e6a7b8c9d')"}[p.Kind]
	run("INSERT INTO er_kinds (id, n, u, b) VALUES (1, 42.00, '" + strings.ToUpper(id) + "', " + raw + ")")
	run("INSERT INTO er_kinds (id, n) VALUES (2, 43)")
	for column, value := range map[string]string{"n": "42", "u": id, "b": "{" + id + "}"} {
		if r, err := opened(item{Name: up("er_kinds"), Column: column}).Look(ctx, somebody(t, value)); err != nil || r.Left != 1 {
			t.Errorf("%s: %+v %v", column, r, err)
		}
	}
	for _, wrong := range []item{{Name: "er_none", Column: "x"}, {Name: up("er_people"), Column: "none"}, {Name: up("er_people")}} {
		_, err := opened(wrong).Check(ctx)
		if err == nil {
			t.Errorf("%+v was accepted", wrong)
		}
		t.Log(err)
	}
}

func TestLiveMongoDB(t *testing.T) {
	p, ctx := livePlace(t, "mongodb"), context.Background()
	p.Items = []item{{Schema: "erase_test", Name: "people", Column: "contact.mail"}, {Schema: "erase_test", Name: "visits", Column: "person"}}
	s, err := open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.(*mongoSystem).client.Database("erase_test")
	if err := db.Drop(ctx); err != nil {
		t.Fatal(err)
	}
	id := bson.NewObjectID()
	_, err = db.Collection("people").InsertMany(ctx, []any{bson.M{"contact": bson.M{"mail": " Zoë@Example.test"}}, bson.M{"contact": bson.A{bson.M{"mail": "zoë@example.test"}}},
		bson.M{"contact": bson.M{"mail": "zoe@example.test"}}, bson.M{"contact": bson.M{"mail": "xzoë@example.test"}}})
	_, err2 := db.Collection("visits").InsertMany(ctx, []any{bson.M{"person": 42}, bson.M{"person": 42.0}, bson.M{"person": "42"}, bson.M{"person": 421}, bson.M{"person": id}, bson.M{"person": id.Hex()}})
	if err = errors.Join(err, err2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]int64{"ZOË@example.test": 2, "42": 3, id.Hex(): 2} {
		who := somebody(t, value)
		r, err := s.Look(ctx, who)
		if err != nil || r.Left != want {
			t.Fatalf("%s: %+v %v", value, r, err)
		}
		p.Approved = nil
		if r, err = s.Erase(ctx, who); err != nil || r.Blocked == "" {
			t.Fatalf("nobody approved this: %+v %v", r, err)
		}
		if r, err = s.Look(ctx, who); err != nil {
			t.Fatal(err)
		}
		p.Approved = rowsOf(r)
		if r, err = s.Erase(ctx, who); err != nil || r.Blocked != "" {
			t.Fatalf("%+v %v", r, err)
		}
		if r, err = s.Look(ctx, who); err != nil || r.Left != 0 {
			t.Fatalf("%s is still there: %+v %v", value, r, err)
		}
	}
	p.Items = []item{{Schema: "erase_test", Name: "nothing", Column: "x"}}
	if _, err := s.Check(ctx); err == nil {
		t.Error("a collection that does not exist was accepted")
	}
}
