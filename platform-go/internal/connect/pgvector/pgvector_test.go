package pgvector

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/searchtest"
	"dcraft/platform/internal/connect/vectors/storetest"
)

// Needs a database that may be changed: PGVECTOR_TEST='{"host":"127.0.0.1","port":"15433","user":"...","password":"...","database":"...","sslmode":"disable"}'
func TestStore(t *testing.T) {
	var login connect.Settings
	if json.Unmarshal([]byte(os.Getenv("PGVECTOR_TEST")), &login) != nil {
		t.Skip("PGVECTOR_TEST is not set")
	}
	ctx, e := context.Background(), storetest.NewEmbeds(t)
	var raw *store
	if _, err := vectors.New(ctx, storetest.Settings(e, login), func(ctx context.Context, login connect.Settings, c vectors.Config) (vectors.Store, error) {
		d, err := connectStore(ctx, login, c)
		raw = d
		return d, err
	}); err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+q(storetest.Schema)+", "+q(strings.ToLower(storetest.Schema))+", "+q(searchtest.Schema)+", "+q(strings.ToLower(searchtest.Schema))+" CASCADE"); err != nil {
		t.Fatal(err)
	}
	storetest.Run(t, e, login, func(s connect.Settings) (connect.Destination, error) { return vectors.New(ctx, s, openStore) }, func(table string) (out []storetest.Found) {
		rows, err := raw.pool.Query(ctx, "SELECT _cdc_text, _cdc_readers, _cdc_limited_to, owner FROM "+full(storetest.Schema, table))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var f storetest.Found
			if err := rows.Scan(&f.Text, &f.Readers, &f.Limited, &f.Owner); err != nil {
				t.Fatal(err)
			}
			out = append(out, f)
		}
		return out
	})
	searchtest.Run(t, e, login, openStore, nil)
	searchtest.Forms(t, e, login, openStore, nil)
	// The index must be usable by a search with rights.
	var n int
	if err := raw.pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM `+full(storetest.Schema, "files")+` WHERE _cdc_readers && $1::text[] AND _cdc_limited_to && $1::text[]
		ORDER BY _cdc_embedding <=> $2::text::vector LIMIT 5) s`, []string{"anyone"}, literal(storetest.Vector("x"))).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a search for a stranger found %d pieces, %v", n, err)
	}
}

// PostgreSQL refuses one value: only that row may fail, and the error must not quote it.
func TestRefusedValueAndManyDimensions(t *testing.T) {
	var login connect.Settings
	if json.Unmarshal([]byte(os.Getenv("PGVECTOR_TEST")), &login) != nil {
		t.Skip("PGVECTOR_TEST is not set")
	}
	ctx, e := context.Background(), storetest.NewEmbeds(t)
	d, err := vectors.New(ctx, storetest.Settings(e, login), openStore)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	files := storetest.Files()
	files.Name = "refused"
	var rows []connect.Row
	for i := range int64(5) {
		rows = append(rows, storetest.File(i, "text", "ann", 1))
	}
	rows[2] = storetest.File(2, "text", "secret\x00value", 1)
	if err := d.Truncate(ctx, files); err != nil {
		t.Fatal(err)
	}
	err = d.Apply(ctx, files, rows)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "22021") {
		t.Fatalf("got %v", err)
	}
	s := storetest.Settings(e, login)
	raw, err := connectStore(ctx, s, vectors.Config{Dims: 3072, Metric: "cosine"})
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.pool.QueryRow(ctx, "SELECT count(*) FROM "+full(storetest.Schema, "refused")).Scan(&n); err != nil || n != 4 {
		t.Fatalf("%d rows were written, %v", n, err)
	}
	for _, dims := range []int{3072, 5000} {
		raw.cfg.Dims = dims
		if _, err := raw.pool.Exec(ctx, "DROP TABLE IF EXISTS "+full(storetest.Schema, "wide")); err != nil {
			t.Fatal(err)
		}
		p := &vectors.Place{Schema: storetest.Schema, Table: "wide", Dims: dims, Metric: "cosine"}
		if err := raw.Create(ctx, p); err != nil {
			t.Fatal(dims, err)
		}
		if err := raw.Create(ctx, p); err != nil {
			t.Fatal(dims, "again", err)
		}
		v := make([]float32, dims)
		v[1] = 0.5
		if err := raw.Put(ctx, p, []vectors.Piece{{Doc: vectors.PieceID("x", 1), Text: "t", Vector: v, Access: vectors.Access{Readers: []string{}, Limited: []string{}}}}); err != nil {
			t.Fatal(dims, err)
		}
		p.Dims++
		raw.cfg.Dims++
		if raw.Create(ctx, p) == nil {
			t.Fatal("other dimensions were accepted")
		}
	}
}

// Somebody may see 3 of 4000 pieces, and they are the farthest from the question. The vector
// index alone would stop long before it reaches them.
func TestFewRightsAmongMany(t *testing.T) {
	var login connect.Settings
	if json.Unmarshal([]byte(os.Getenv("PGVECTOR_TEST")), &login) != nil {
		t.Skip("PGVECTOR_TEST is not set")
	}
	ctx := context.Background()
	c := vectors.Config{Dims: 3, Metric: "l2"}
	s, err := connectStore(ctx, login, c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := &vectors.Place{Schema: storetest.Schema, Table: "many", Dims: 3, Metric: "l2"}
	if _, err := s.pool.Exec(ctx, "DROP TABLE IF EXISTS "+pieces(p)); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	var list []vectors.Piece
	for i := range 4000 {
		who, far := "g/Other", float32(i%100)/100
		if i < 3 {
			who, far = "u/Ann", 1000+float32(i)
		}
		list = append(list, vectors.Piece{Doc: vectors.PieceID("many", i), Text: "t", Vector: []float32{1, far, float32(i % 7)},
			Access: vectors.Access{Readers: []string{who}, Limited: []string{"anyone"}}})
	}
	if err := s.Put(ctx, p, list); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, "ANALYZE "+pieces(p)); err != nil {
		t.Fatal(err)
	}
	for _, ready := range []bool{false, true} { // without and with the iterative scan of 0.8
		if ready {
			if err := s.Ready(ctx); err != nil {
				t.Fatal(err)
			}
		}
		hits, err := s.Find(ctx, p, vectors.Query{Vector: []float32{1, 0, 0}, Limit: 3, Who: []vectors.Who{{Readers: []string{"u/Ann"}, Limited: []string{"anyone"}}}})
		if err != nil || len(hits) != 3 || hits[0].Doc != list[0].Doc {
			t.Fatalf("found %d, %v", len(hits), err)
		}
	}
}

// Two connections that begin at the same time both find no schema. The second one waits for the first and then goes on.
func TestSchemaMadeMeanwhile(t *testing.T) {
	var login connect.Settings
	if json.Unmarshal([]byte(os.Getenv("PGVECTOR_TEST")), &login) != nil {
		t.Skip("PGVECTOR_TEST is not set")
	}
	ctx := context.Background()
	s, err := connectStore(ctx, login, vectors.Config{Dims: 3, Metric: "l2"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	clean := func() { _, _ = s.pool.Exec(ctx, "DROP SCHEMA IF EXISTS cdc_meanwhile CASCADE") }
	clean()
	defer clean()
	other, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, "CREATE SCHEMA cdc_meanwhile"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- s.Create(ctx, &vectors.Place{Schema: "cdc_meanwhile", Table: "t", Dims: 3, Metric: "l2"})
	}()
	select {
	case err := <-done:
		t.Fatalf("it did not wait for the other one: %v", err)
	case <-time.After(time.Second):
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
