package main

import (
	"context"

	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/rest"
	"github.com/apache/iceberg-go/table"
)

// Needs a real catalog: LAKE_TEST_SETTINGS as for TestLive.
func TestOneStepLive(t *testing.T) {
	given := os.Getenv("LAKE_TEST_SETTINGS")
	if given == "" {
		t.Skip("LAKE_TEST_SETTINGS is not set")
	}
	var s Settings
	if err := json.Unmarshal([]byte(given), &s); err != nil {
		t.Fatal("LAKE_TEST_SETTINGS cannot be read")
	}
	ctx := context.Background()
	cat, err := OpenCatalog(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	ns := "one_step_test"
	if err := cat.CreateNamespace(ctx, table.Identifier{ns}, nil); err != nil && !errors.Is(err, catalog.ErrNamespaceAlreadyExists) {
		t.Fatal(err)
	}
	sc := iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64})
	many, ok := catalog.As[catalog.TransactionalCatalog](cat)
	if !ok {
		t.Fatal("no commit of several tables")
	}
	ids := []table.Identifier{{ns, "b"}, {ns, "a"}}
	for _, id := range ids {
		_ = cat.DropTable(ctx, id)
		if _, err := cat.CreateTable(ctx, id, sc); err != nil {
			t.Fatal(err)
		}
	}
	change := func(value string) []table.TableCommit {
		var out []table.TableCommit
		for _, id := range ids {
			now, err := cat.LoadTable(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, table.TableCommit{Identifier: id, Requirements: []table.Requirement{table.AssertTableUUID(now.Metadata().TableUUID())},
				Updates: []table.Update{table.NewSetPropertiesUpdate(iceberg.Properties{"seen": value})}})
		}
		return out
	}
	expect := func(want string) {
		t.Helper()
		for _, id := range ids {
			if now, err := cat.LoadTable(ctx, id); err != nil || now.Properties()["seen"] != want {
				t.Fatalf("%v has not %q (%v)", id, want, err)
			}
		}
	}
	if err := many.CommitTransaction(ctx, change("first")); err != nil {
		t.Fatal(err)
	}
	expect("first")
	bad := change("second")
	bad[1].Requirements = []table.Requirement{table.AssertCurrentSchemaID(77)} // the other table could be written
	if err := many.CommitTransaction(ctx, bad); !lostRace(err) {
		t.Fatalf("a conflict is reported as %v", err)
	}
	expect("first")
	for _, id := range ids {
		_ = cat.DropTable(ctx, id)
	}
}

// moved is a SQL catalog whose list changes between reading a table and moving its row.
type moved struct {
	catalog.Catalog
	after func(table.Identifier)
}

func (m *moved) LoadTable(ctx context.Context, id table.Identifier) (*table.Table, error) {
	t, err := m.Catalog.LoadTable(ctx, id)
	m.after(id)
	return t, err
}

func TestSQLCatalogMovesAllTablesOrNone(t *testing.T) {
	given := os.Getenv("LAKE_TEST_SETTINGS")
	if !strings.Contains(given, `"sql"`) {
		t.Skip("LAKE_TEST_SETTINGS names no SQL catalog")
	}
	var s Settings
	_ = json.Unmarshal([]byte(given), &s)
	ctx := context.Background()
	opened, err := OpenCatalog(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	cat := opened.(*sqlCatalog)
	_ = cat.CreateNamespace(ctx, table.Identifier{"moves"}, nil)
	sc := iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64})
	var commits []table.TableCommit
	for _, name := range []string{"a", "b"} {
		id := table.Identifier{"moves", name}
		_ = cat.DropTable(ctx, id)
		if _, err := cat.CreateTable(ctx, id, sc); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = opened.DropTable(ctx, id) }()
		commits = append(commits, table.TableCommit{Identifier: id, Updates: []table.Update{table.NewSetPropertiesUpdate(iceberg.Properties{"mine": "1"})}})
	}
	inner := cat.Catalog
	cat.Catalog = &moved{inner, func(id table.Identifier) {
		if id[1] != "b" {
			return
		}
		now, err := inner.LoadTable(ctx, id)
		if err == nil {
			_, _, err = inner.CommitTable(ctx, id, nil, []table.Update{table.NewSetPropertiesUpdate(iceberg.Properties{"theirs": "1"})})
		}
		if err != nil || now == nil {
			t.Fatal(err)
		}
	}}
	if err := cat.CommitTransaction(ctx, commits); !lostRace(err) {
		t.Fatalf("a lost race is reported as %v", err)
	}
	for _, name := range []string{"a", "b"} {
		now, err := inner.LoadTable(ctx, table.Identifier{"moves", name})
		if err != nil || now.Properties()["mine"] != "" {
			t.Fatalf("%s was changed (%v)", name, err)
		}
	}
}

func TestServersWithoutOneStep(t *testing.T) {
	ctx := context.Background()
	for code, want := range map[int]bool{404: true, 405: true, 501: true, 400: true, 401: false, 403: false, 409: false, 500: false, 503: false} {
		meta := newSinkRun(t, 2)
		known, err := meta.w.loadOrCreate(ctx, "s", "x", func() (*iceberg.Schema, error) {
			return iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64}), nil
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/config"):
				_, _ = w.Write([]byte(`{"defaults":{},"overrides":{}}`))
			case r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]any{"metadata-location": known.MetadataLocation(), "metadata": known.Metadata()})
			default:
				w.WriteHeader(code)
			}
		}))
		cat, err := rest.NewCatalog(ctx, "r", srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		id := table.Identifier{"s", "x"}
		step := &oneStep{Catalog: cat, order: []string{"s.x"}, changes: map[string]*table.TableCommit{"s.x": {Identifier: id}}}
		if err := step.send(ctx); err == nil || errors.Is(err, errNoOneStep) != want {
			t.Errorf("answer %d: %v", code, err)
		}
		srv.Close()
	}
}
