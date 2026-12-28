package main

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	sf "github.com/snowflakedb/gosnowflake/v2"
)

// With a client of Snowflake's protocol only the text for the engine can be read like Trino's.
func TestGuardReadsWhatASnowflakeClientMeans(t *testing.T) {
	_, h := fluxServer(t, "enforce")
	body := `{"sql":"SELECT * FROM lake.t // it's fine","translated_sql":"SELECT * FROM lake.t","engine_type":"trino"}`
	for path, want := range map[string]string{
		"/v1/queryflux/guard?client=snowflake": "deny",
		"/v1/queryflux/guard?client=trino":     "warn", // a quote that never ends: not certain
	} {
		var a guardAnswer
		if call(t, h, path, body, &a); a.Action != want {
			t.Errorf("%s: %+v, want %s", path, a, want)
		}
	}
}

// TestSnowflakeDriver talks to a running gateway/queryflux with its Snowflake profile, through
// Snowflake's own driver. SNOWFLAKE_GATEWAY is host:port, SNOWFLAKE_GATEWAY_USER is name:password.
// The policy service must refuse queries with the word "expensive".
func TestSnowflakeDriver(t *testing.T) {
	host, port, found := strings.Cut(os.Getenv("SNOWFLAKE_GATEWAY"), ":")
	user, password, _ := strings.Cut(os.Getenv("SNOWFLAKE_GATEWAY_USER"), ":")
	if !found {
		t.Skip("SNOWFLAKE_GATEWAY is not set")
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	open := func(password string) *sql.DB {
		dsn, err := sf.DSN(&sf.Config{Account: "gateway", User: user, Password: password, Host: host, Port: n,
			Protocol: "http", Database: "iceberg", Warehouse: "trino", LoginTimeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("snowflake", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := open(password)
	var word string
	if err := db.QueryRowContext(ctx, "select iff(1 = 1, 'yes', 'no')").Scan(&word); err != nil || word != "yes" {
		t.Errorf("a query of this dialect: %q, %v", word, err)
	}
	if _, err := db.QueryContext(ctx, "select 'expensive'"); err == nil || !strings.Contains(err.Error(), "Cost rule") {
		t.Errorf("a refused query must say why: %v", err)
	}
	for _, q := range []string{"create table iceberg.lake.t (a int)", "select * from snowflake.account_usage.query_history"} {
		if _, err := db.QueryContext(ctx, q); err == nil {
			t.Errorf("%s ran", q)
		}
	}
	if err := open("wrong-password-0123").PingContext(ctx); err == nil {
		t.Error("a wrong password was taken")
	}
}
