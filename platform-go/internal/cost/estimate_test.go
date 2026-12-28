package cost

import (
	"strings"
	"testing"
)

func TestEstimates(t *testing.T) {
	state := newState(t)
	for _, c := range []struct {
		engine, sql string
		bytes       int64 // -1: not known
		sure        bool
	}{
		{"trino", "SELECT * FROM lake.orders", 10_000, true},
		{"trino", "SELECT id FROM iceberg.lake.orders", 100, true},
		{"trino", `SELECT "ID" FROM "iceberg"."lake"."orders"`, 100, true},
		{"trino", "SELECT * FROM lake.orders WHERE day = DATE '2026-12-02'", 2_500, true},
		{"trino", "SELECT id FROM lake.orders WHERE day IN ('2026-12-01','2026-12-03')", 100, true},
		{"trino", "SELECT id FROM (SELECT * FROM lake.orders) x WHERE day = DATE '2026-12-02'", 50, true},
		{"trino", "SELECT * FROM lake.orders WHERE day = DATE '2027-01-01'", 0, true},
		{"trino", "SELECT * FROM lake.orders WHERE day = DATE '2026-12-02' OR id = 3", 10_000, false},
		{"trino", "SELECT count(*) FROM lake.orders", 0, true},
		{"trino", "SELECT o.id, s.x FROM lake.orders o JOIN lake.small s ON o.id = s.id", 110, true},
		{"trino", "SELECT id FROM lake.orders UNION ALL SELECT id FROM lake.small", 107, true},
		{"trino", "SELECT id FROM lake.small WHERE id IN (SELECT id FROM lake.orders)", 107, true},
		{"trino", "INSERT INTO lake.z SELECT id FROM lake.orders", 100, true},
		{"trino", "SELECT 1", 0, true},
		{"trino", "SELECT 'x FROM lake.orders' AS a, id FROM lake.small -- lake.orders", 7, true},
		{"trino", "SELECT /* lake.orders */ id FROM lake.small", 7, true},
		// A WITH query runs again for each use on Trino, once on DuckDB.
		{"trino", "WITH a AS (SELECT id FROM lake.orders) SELECT x.id FROM a x JOIN a y ON x.id = y.id", 200, true},
		{"duckdb", "WITH a AS (SELECT id FROM lake.orders) SELECT x.id FROM a x JOIN a y ON x.id = y.id", 100, true},
		{"duckdb", "FROM lake.orders SELECT id", 100, true},
		{"databricks", "SELECT * EXCEPT (payload) FROM lake.orders", 2_000, true},
		{"databricks", "SELECT `id` FROM `lake`.`orders`", 100, true},
		{"snowflake", "SELECT * EXCLUDE (payload) FROM lake.orders // all", 2_000, true},
		{"snowflake", "SELECT payload:customer.name::string FROM lake.orders", 8_000, true},
		{"bigquery", "SELECT id FROM `lake`.`orders` # all", 100, true},
		// The most a query can read, but not what it will.
		{"trino", "SELECT * FROM lake.orders LIMIT 10", 10_000, false},
		{"trino", "SELECT id FROM lake.stale", 50, false},
		// Not known at all.
		{"trino", "SELECT * FROM lake.nope", -1, false},
		{"trino", "SELECT * FROM postgres.lake.orders", -1, false},
		{"trino", "SELECT 'open FROM lake.orders", -1, false},
	} {
		est := estimates.estimate(state, c.engine, c.sql)
		got := int64(-1)
		if est.Bytes != nil {
			got = *est.Bytes
		}
		if got != c.bytes || est.sure() != c.sure {
			t.Errorf("%s: %s\n got %d sure=%v (%s), want %d sure=%v",
				c.engine, c.sql, got, est.sure(), strings.Join(est.Reasons, "; "), c.bytes, c.sure)
		}
	}
}

func TestShapeHidesValuesAndJoinsNearlyEqualQueries(t *testing.T) {
	state := newState(t)
	a := describe(state, "trino", "SELECT id FROM lake.orders WHERE cust = 'ann@example.com' AND id IN (1, 2, 3)")
	b := describe(state, "trino", "select id from lake.orders\n where cust = 'x' and id in (9) -- note")
	if strings.Contains(a.Shape, "ann") || strings.Contains(b.Shape, "note") {
		t.Fatalf("a value or comment is left in %q or %q", a.Shape, b.Shape)
	}
	if a.Fingerprint != b.Fingerprint || a.Exact == b.Exact {
		t.Fatalf("want one shape and two texts: %q, %q", a.Shape, b.Shape)
	}
	if open := describe(state, "trino", "SELECT 1 WHERE a = 'secret"); strings.Contains(open.Shape, "secret") {
		t.Fatalf("an open quote shows its text: %q", open.Shape)
	}
}

// Hostile text must end quickly, without a panic and without a confident wrong answer.
func TestHostileSQL(t *testing.T) {
	state := newState(t)
	deep := strings.Repeat("(", 5000) + "SELECT * FROM lake.orders" + strings.Repeat(")", 5000)
	bomb := "WITH a0 AS (SELECT * FROM lake.orders)"
	for i := 1; i < 40; i++ {
		n := string(rune('a'+i%26)) + strings.Repeat("x", i)
		before := "a0"
		if i > 1 {
			before = string(rune('a'+(i-1)%26)) + strings.Repeat("x", i-1)
		}
		bomb += ", " + n + " AS (SELECT p.id FROM " + before + " p JOIN " + before + " q ON p.id = q.id)"
		if i == 39 {
			bomb += " SELECT * FROM " + n
		}
	}
	for name, sql := range map[string]string{
		"deep": deep, "bomb": bomb,
		"wide":    "SELECT " + strings.Repeat("id, ", 200_000) + "id FROM lake.orders",
		"unions":  strings.Repeat("SELECT * FROM lake.orders UNION ALL ", 5000) + "SELECT 1",
		"garbage": "\x00\xff\xfe SELECT ((( FROM , , lake.orders WHERE ))) '",
		"comment": "SELECT /* /* */ * FROM lake.orders",
		"empty":   ";;;",
	} {
		t.Run(name, func(t *testing.T) {
			est := estimates.estimate(state, "trino", sql)
			if est.sure() && est.Bytes != nil && *est.Bytes < ordersBytes && name != "empty" && name != "wide" {
				t.Errorf("a confident %d bytes for a query that reads all of lake.orders", *est.Bytes)
			}
		})
	}
}

func FuzzEstimate(f *testing.F) {
	for _, s := range []string{"SELECT * FROM lake.orders WHERE day > '2026-12-01'", "WITH a AS (SELECT 1) SELECT * FROM a",
		"SELECT a.b.c, x -> y FROM lake.orders, LATERAL (SELECT 1)", "FROM lake.orders SELECT id", "'"} {
		f.Add(s, "trino")
		f.Add(s, "snowflake")
	}
	f.Fuzz(func(t *testing.T, sql, engine string) {
		state := newState(t)
		est := estimates.estimate(state, engine, sql)
		if est.Bytes != nil && *est.Bytes < 0 {
			t.Fatalf("negative size for %q", sql)
		}
		describe(state, engine, sql)
	})
}
