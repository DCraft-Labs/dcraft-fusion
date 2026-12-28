package snowflake

import (
	"context"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
)

// The statements are checked here. Whether Snowflake removes the right rows shows TestOnServer.
func TestReload(t *testing.T) {
	ctx, f := context.Background(), &fake{have: map[string]bool{"ORDERS": true}}
	d, target := session(f), small()
	mark, err := d.StartReload(ctx, target, "x1")
	if err != nil || mark != "x1" {
		t.Fatal(mark, err)
	}
	if want := `CREATE OR REPLACE TRANSIENT TABLE "DB"."DW"."ORDERS__CDC_RELOAD" DATA_RETENTION_TIME_IN_DAYS = 0 AS SELECT "ID" FROM "DB"."DW"."ORDERS" WHERE FALSE`; f.log[1] != want {
		t.Fatalf("got %s", f.log[1])
	}
	target.Mark = mark
	rows := []connect.Row{{Key: []any{int64(1)}, Values: []any{int64(1), "1", nil}}, {Key: []any{int64(2)}, Delete: true}}
	f.log = nil
	if err := d.Apply(ctx, target, rows); err != nil {
		t.Fatal(err)
	}
	if got := words(f.log); got != "CREATE UPLOAD BEGIN MERGE INSERT COMMIT REMOVE" { // the keys are stored with the rows
		t.Fatalf("got %s", got)
	}
	if want := `INSERT INTO "DB"."DW"."ORDERS__CDC_RELOAD" ("ID") SELECT TO_NUMBER($1:k0::VARCHAR, 19, 0) FROM @"DB"."DW"."CDC_CONNECT_STAGE"/batch-1.json.gz WHERE $1:d::VARCHAR IS NULL`; f.log[4] != want {
		t.Fatalf("got %s", f.log[4])
	}

	f.have["ORDERS__CDC_RELOAD"], f.log = true, nil
	n, err := d.EndReload(ctx, target, mark, true)
	if err != nil || n != 3 || words(f.log) != "SELECT BEGIN DELETE COMMIT DROP" {
		t.Fatal(n, err, words(f.log))
	}
	if want := `DELETE FROM "DB"."DW"."ORDERS" t WHERE NOT EXISTS (SELECT 1 FROM "DB"."DW"."ORDERS__CDC_RELOAD" w WHERE w."ID" = t."ID")`; f.log[2] != want {
		t.Fatalf("got %s", f.log[2])
	}

	f.have["ORDERS__CDC_RELOAD"], f.log = false, nil // it had ended before a kill
	if n, err := d.EndReload(ctx, target, mark, true); err != nil || n != 0 || strings.Contains(words(f.log), "DELETE") {
		t.Fatal("a reload that has ended must remove nothing", n, err, f.log)
	}
	f.log = nil
	if err := d.Apply(ctx, target, rows); err != nil || strings.Contains(words(f.log), "INSERT") {
		t.Fatal(err, words(f.log))
	}
	f.have["ORDERS__CDC_RELOAD"], f.log = true, nil
	if n, err := d.EndReload(ctx, target, mark, false); err != nil || n != 0 || words(f.log) != "SELECT DROP" {
		t.Fatal(n, err, words(f.log))
	}
	f.log = nil
	if _, err := d.Erase(ctx, target, "ID", []string{"7"}); err != nil || words(f.log) != "SELECT BEGIN DELETE DELETE COMMIT" {
		t.Fatal("the keys of the reload must be erased too", err, words(f.log))
	}
	f.have["ORDERS"] = false
	if mark, err := d.StartReload(ctx, target, "x2"); err != nil || mark != "" {
		t.Fatal("a table that is gone has no old rows", mark, err)
	}
}
