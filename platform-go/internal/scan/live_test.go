package scan

import (
	"context"
	"math/rand/v2"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
)

// SCAN_TEST_POSTGRES is a server with wal_level=logical that may be changed. SCAN_TEST_S3 is the
// address of a storage that speaks S3 and has the bucket "lake"; it needs the first one too.
func server(t *testing.T) (string, *pgx.Conn) {
	address := os.Getenv("SCAN_TEST_POSTGRES")
	if address == "" {
		t.Skip("needs SCAN_TEST_POSTGRES")
	}
	conn, err := pgx.Connect(t.Context(), address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return address, conn
}

func do(t *testing.T, conn *pgx.Conn, statements ...string) {
	t.Helper()
	for _, s := range statements {
		if _, err := conn.Exec(t.Context(), s); err != nil {
			t.Fatal(s, err)
		}
	}
}

func TestLivePostgres(t *testing.T) {
	address, conn := server(t)
	do(t, conn, `DROP SCHEMA IF EXISTS scanned CASCADE`, `CREATE SCHEMA scanned`,
		`CREATE TABLE scanned.people (id int, "Contact" text, born date, note text, photo bytea, tags text[])`,
		`INSERT INTO scanned.people SELECT g, 'person' || g || '@example.com', '2000-01-01', 'nothing `+canary+`', '\x00', '{a,b}' FROM generate_series(1, 500) g`,
		`CREATE TABLE scanned.empty (id int)`, `CREATE TABLE scanned.none ()`,
		`SELECT pg_create_logical_replication_slot('scan_test', 'pgoutput')`, `CREATE TABLE scanned.big AS SELECT g, repeat('x', 100) AS filler FROM generate_series(1, 200000) g`, `ANALYZE scanned.big`)
	t.Cleanup(func() { _, _ = conn.Exec(context.Background(), `SELECT pg_drop_replication_slot('scan_test')`) })
	r, err := PostgresLog(t.Context(), address)
	if err != nil {
		t.Fatal(err)
	}
	has(t, text(t, r), "Nobody reads from the slot scan_test", "Log on disk")

	do(t, conn, `DROP ROLE IF EXISTS scan_small`, `CREATE ROLE scan_small LOGIN PASSWORD 'small'`)
	u, _ := url.Parse(address)
	u.User = url.UserPassword("scan_small", "small")
	if r, err = PostgresLog(t.Context(), u.String()); err != nil {
		t.Fatal(err)
	}
	has(t, text(t, r), "The size of the log on disk could not be read")

	r, err = PersonalPostgres(t.Context(), address, "scanned.*", 100, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	page := text(t, r)
	has(t, page, "<td>scanned.people</td><td>contact</td><td>email</td>", "<td>photo</td>")
	if strings.Contains(page, "example.com") || strings.Contains(page, "Not read") {
		t.Error("a value, or a table that could not be read")
	}
	if r, err = PersonalPostgres(t.Context(), u.String(), "scanned.*", 100, func(string) {}); err != nil {
		t.Fatal(err)
	}
	has(t, text(t, r), "3 tables could not be read", "permission denied")
	u.User = url.UserPassword("scan_small", canary)
	if _, err = PostgresLog(t.Context(), u.String()); err == nil || strings.Contains(err.Error(), canary) {
		t.Error("a wrong password must be reported without showing it")
	}
}

func TestLiveIceberg(t *testing.T) {
	address, conn := server(t)
	storage := os.Getenv("SCAN_TEST_S3")
	if storage == "" {
		t.Skip("needs SCAN_TEST_S3")
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "")
	do(t, conn, `DROP TABLE IF EXISTS iceberg_tables, iceberg_namespace_properties`)
	o := Iceberg{Type: "sql", Name: "main", URI: address, Warehouse: "s3://lake/wh", Region: "us-east-1", S3Endpoint: storage, Most: 10}
	if _, err := o.Scan(t.Context(), func(string) {}); err == nil {
		t.Error("a catalog that is not there must not be made")
	}
	var there bool
	if err := conn.QueryRow(t.Context(), `SELECT to_regclass('iceberg_tables') IS NOT NULL`).Scan(&there); err != nil || there {
		t.Fatal("a scan made tables", err)
	}
	cat, err := lake.OpenCatalog(t.Context(), lake.Settings{Catalog: "sql", Name: "main", URI: address, Warehouse: o.Warehouse, OwnIdentity: true, AWS: lake.AWS{Region: "us-east-1"},
		Properties: map[string]string{"s3.endpoint": storage, "s3.region": "us-east-1", "s3.force-virtual-addressing": "false"}})
	if err != nil {
		t.Fatal(err)
	}
	w := laketest.On(t, cat, "sales", 2)
	for range 8 {
		if err := w.Batch(rand.New(rand.NewPCG(1, 2)), 5, 50); err != nil {
			t.Fatal(err)
		}
	}
	r, err := o.Scan(t.Context(), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	page := text(t, r)
	has(t, page, "<td>sales.t</td>", "files are small", "only there for old versions")
	if strings.Contains(page, "not checked") {
		t.Error("something was not checked")
	}
	if r, err = o.PersonalIceberg(t.Context(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	has(t, text(t, r), "Tables looked at</dt><dd>1<")
	o.Tables = "other.*"
	if r, err = o.Scan(t.Context(), func(string) {}); err != nil || len(r.Tables[0].Rows) != 0 {
		t.Error("the pattern does not count", err)
	}
}
