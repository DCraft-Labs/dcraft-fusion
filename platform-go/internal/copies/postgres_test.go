package copies

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"dcraft/platform/internal/connect"

	_ "dcraft/platform/internal/connect/localtest"
)

// Needs a database that may be changed: COPIES_POSTGRES_TEST='{"host":"127.0.0.1","port":25432,"username":"...","password":"...","database_name":"..."}'
func TestPostgres(t *testing.T) {
	raw := os.Getenv("COPIES_POSTGRES_TEST")
	if raw == "" {
		t.Skip("COPIES_POSTGRES_TEST is not set")
	}
	pl := &place{Kind: "postgres", Connections: []string{"b", "a", "a"}}
	if err := json.Unmarshal([]byte(raw), &pl.Settings); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 50*time.Second)
	defer stop()
	c, err := open(ctx, pl)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pg := c.(*postgres)
	run := func(sql string, args ...any) {
		t.Helper()
		if _, err := pg.conn.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	run(`DROP SCHEMA IF EXISTS "Copies" CASCADE`)
	run(`CREATE SCHEMA "Copies"`)
	defer run(`DROP SCHEMA "Copies" CASCADE`)
	for _, x := range []struct{ typ, rows, person string }{
		{"text", `(1,'Ada@x.io'),(2,E'\u00a0ada@X.io \n'),(3,'ada@x.io.uk'),(4,NULL)`, "ada@x.io"},
		{"varchar(40)", `(1,'ÄDA'),(2,'äda'),(3,'ada'),(4,NULL)`, "äda"},
		{"bigint", `(1,7),(2,7),(3,77),(4,NULL)`, "7"},
		{"numeric(9,2)", `(1,7),(2,7.00),(3,7.10),(4,NULL)`, "7"},
		{"uuid", `(1,'30313233-3435-3637-3839-616263646566'),(2,'30313233343536373839616263646566'),(3,gen_random_uuid()),(4,NULL)`, "30313233-3435-3637-3839-616263646566"},
		{"bytea", `(1,'\x6162'),(2,'\x616200'),(3,'\x6163'),(4,NULL)`, "ab"},
	} {
		run(`DROP TABLE IF EXISTS "Copies"."People"`)
		run(`CREATE TABLE "Copies"."People" (id int PRIMARY KEY, "Who" ` + x.typ + `)`)
		run(`INSERT INTO "Copies"."People" VALUES ` + x.rows)
		table := &connect.Target{Schema: "Copies", Name: "People"}
		if n, err := c.Erase(ctx, table, "who", []string{x.person}); err != nil || n != 2 {
			t.Fatalf("%s: %d rows, %v", x.typ, n, err)
		}
		var left []string
		if err := c.(connect.Lister).Values(ctx, table, "who", func(v string) error { left = append(left, v); return nil }); err != nil {
			t.Fatal(err)
		}
		if len(left) == 0 || slices.Contains(left, x.person) {
			t.Fatalf("%s: left %v", x.typ, left)
		}
		var rows int
		if err := pg.conn.QueryRow(ctx, `SELECT count(*) FROM "Copies"."People"`).Scan(&rows); err != nil || rows != 2 {
			t.Fatalf("%s: %d rows are left, %v", x.typ, rows, err)
		}
	}
	if len(pg.notes) != 0 {
		t.Fatalf("notes %v", pg.notes)
	}

	if n, err := c.Erase(ctx, &connect.Target{Schema: "Copies", Name: "Nothing"}, "who", []string{"x"}); err != nil || n != 0 || len(pg.notes) != 1 {
		t.Fatalf("a missing table: %d, %v, %v", n, err, pg.notes)
	}
	if _, err := c.Erase(ctx, &connect.Target{Schema: "Copies", Name: "People"}, "nobody", []string{"x"}); err == nil || !strings.Contains(err.Error(), "no column") {
		t.Fatalf("got %v", err)
	}

	// Another table refers to the person: nothing is deleted, and the message names no value.
	run(`DROP TABLE "Copies"."People"`)
	run(`CREATE TABLE "Copies"."People" (id int, who text PRIMARY KEY)`)
	run(`CREATE TABLE "Copies"."Orders" (who text CONSTRAINT of_person REFERENCES "Copies"."People")`)
	run(`INSERT INTO "Copies"."People" VALUES (1,'ada@x.io')`)
	run(`INSERT INTO "Copies"."Orders" VALUES ('ada@x.io')`)
	if _, err := c.Erase(ctx, &connect.Target{Schema: "Copies", Name: "People"}, "who", []string{"ada@x.io"}); err == nil ||
		!strings.Contains(err.Error(), "of_person") || strings.Contains(err.Error(), "ada@") {
		t.Fatalf("got %v", err)
	}

	// The keys that a running reload has written are kept in a side table.
	run(`DROP TABLE "Copies"."Orders"`)
	run(`CREATE TABLE "Copies"."_cdc_reload_People" (who text PRIMARY KEY)`)
	run(`INSERT INTO "Copies"."_cdc_reload_People" VALUES ('Ada@x.io'),('b')`)
	if n, err := c.Erase(ctx, &connect.Target{Schema: "Copies", Name: "People", Keys: []string{"who"}}, "who", []string{"ada@x.io"}); err != nil || n != 1 {
		t.Fatalf("%d, %v", n, err)
	}
	var keys string
	if err := pg.conn.QueryRow(ctx, `SELECT string_agg(who, ',') FROM "Copies"."_cdc_reload_People"`).Scan(&keys); err != nil || keys != "b" {
		t.Fatalf("left %q, %v", keys, err)
	}

	// It waits for the writer of any of its connections.
	other, err := pgx.ConnectConfig(ctx, pg.conn.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(ctx)
	tx, err := other.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('dcraft:b', 0))"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.Erase(ctx, &connect.Target{Schema: "Copies", Name: "People"}, "who", []string{"ada@x.io"})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("it did not wait for the writer: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
