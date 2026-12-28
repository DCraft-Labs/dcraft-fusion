package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/warehouse/trial"
)

func TestStatements(t *testing.T) {
	target := &connect.Target{Schema: "dw", Name: "a`b", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Long}, {Name: "x\\", Type: connect.Boolean}}}
	got := createTable(target, "ReplacingMergeTree(v, d)", " SETTINGS s = 1")
	want := "CREATE TABLE IF NOT EXISTS `dw`.`a\\`b__versions` (`id` Int64, `x\\\\` Nullable(Bool), `_cdc_version` UInt64, `_cdc_deleted` UInt8) ENGINE = ReplacingMergeTree(v, d) ORDER BY (`id`) SETTINGS s = 1 COMMENT '" + ours + "'"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	target.Columns[1].Name = version
	if usable(target) == nil {
		t.Error("a column with the name of the version was accepted")
	}
}

func TestErrorsHoldNoValues(t *testing.T) {
	for _, err := range []error{&ch.Exception{Code: 27, Message: "Cannot parse 'secret'"}, &ch.Exception{Code: 999, Message: "secret"}, errors.New("secret is too long")} {
		if got := refused(err); strings.Contains(got.Error(), "secret") {
			t.Errorf("got %v", got)
		}
	}
	if refused(nil) != nil || explain(nil) != nil {
		t.Error("no error became one")
	}
}

// Needs a ClickHouse in which the database cdc_trial may be made and dropped:
// CONNECT_TEST_CLICKHOUSE=localhost:9000 CONNECT_TEST_CLICKHOUSE_PASSWORD=...
func TestOnServer(t *testing.T) {
	at := os.Getenv("CONNECT_TEST_CLICKHOUSE")
	if at == "" {
		t.Skip("CONNECT_TEST_CLICKHOUSE is not set")
	}
	host, port, err := net.SplitHostPort(at)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	open := func() connect.Destination {
		d, err := open(ctx, connect.Settings{"host": host, "port": port, "username": "default", "password": os.Getenv("CONNECT_TEST_CLICKHOUSE_PASSWORD"), "tls": false})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := open().(*destination)
	defer d.Close()
	drop := func() {
		if err := d.db.Exec(ctx, "DROP DATABASE IF EXISTS cdc_trial SYNC"); err != nil {
			t.Fatal(err)
		}
	}
	drop()
	defer drop()
	from := func(source string, target *connect.Target) map[string]map[string]string {
		var cols []string
		for _, c := range target.Columns {
			cols = append(cols, "ifNull(toString("+quote(c.Name)+"), 'NULL')")
		}
		rows, err := d.db.Query(ctx, "SELECT ["+strings.Join(cols, ", ")+"] FROM "+source)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]map[string]string{}
		for rows.Next() {
			var line []string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			if out[line[0]] != nil {
				t.Fatalf("the key %s is there twice", line[0])
			}
			out[line[0]] = map[string]string{}
			for i, c := range target.Columns {
				out[line[0]][c.Name] = line[i]
			}
		}
		if rows.Err() != nil {
			t.Fatal(rows.Err())
		}
		return out
	}
	trial.Run(t, open, "cdc_trial", "or`ders", func(_ *testing.T, target *connect.Target) map[string]map[string]string {
		return from(view(target), target)
	},
		map[string]string{"Part `x": "a'\\b", "ok": "true", "small": "-7", "f": "1.5", "d": "0.1", "price": "-19.9", "big": "1234567890123456789012345678.0123456789",
			"day": "2026-12-24", "at": "2026-12-24 10:15:30.123456", "atz": "2026-12-24 10:15:30.123456", "clock": "10:15:30.5", "mail": "one", "raw": "\x00\xff\n",
			"doc": `{"a":{"b":[1,"ü\n"]}}`, "list": "[1,2]", connect.Misfits: "NULL"})

	// An older state may not come back when the newest one of a person is erased.
	target := trial.Target("cdc_trial", "erase")
	dest := open()
	defer dest.Close()
	for _, step := range []func() error{
		func() error { return dest.Prepare(ctx, target) },
		func() error { return d.db.Exec(ctx, "SYSTEM STOP MERGES "+store(target)) },
		func() error {
			return dest.Apply(ctx, target, []connect.Row{trial.Row(1, "before"), trial.Row(2, "anna")})
		},
		func() error {
			return dest.Apply(ctx, target, []connect.Row{trial.Row(1, "anna"), trial.Row(2, "after")})
		},
		func() error { return d.db.Exec(ctx, "SYSTEM START MERGES "+store(target)) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	n, err := dest.(connect.Eraser).Erase(ctx, target, "mail", []string{"Anna"})
	if err != nil || n != 2 {
		t.Fatalf("%d, %v", n, err)
	}
	if got := from(view(target), target); len(got) != 1 || got["2"]["mail"] != "after" {
		t.Fatalf("after erasing there is %v", got)
	}
	var left uint64
	if err := d.db.QueryRow(ctx, "SELECT count() FROM "+store(target)+" WHERE mail = 'anna'").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d old states of the person are left, %v", left, err)
	}
	if err := d.db.Exec(ctx, "CREATE TABLE cdc_trial.mine (id Int64) ENGINE = Memory"); err != nil {
		t.Fatal(err)
	}
	if err := dest.Prepare(ctx, trial.Target("cdc_trial", "mine")); err == nil || !strings.Contains(err.Error(), "not made by this service") {
		t.Fatalf("a table of somebody else: %v", err)
	}
	bad, _ := open2(ctx, host, port)
	if err := bad.Check(ctx); err == nil || strings.Contains(fmt.Sprint(err), "wrong-one") {
		t.Fatalf("a wrong password: %v", err)
	}
}

func open2(ctx context.Context, host, port string) (connect.Destination, error) {
	return open(ctx, connect.Settings{"host": host, "port": port, "username": "default", "password": "wrong-one", "tls": false})
}
