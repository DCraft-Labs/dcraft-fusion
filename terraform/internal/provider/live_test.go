package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"os"
	"strings"
	"testing"

	"dcraft/platform/internal/setup"
)

const canary = "canary-7c1-secret"

// TestLive needs a throwaway installation: LIVE_DCRAFT_URL, _USER and _PASSWORD. The test
// control-plane/tests/connect_live/test_terraform.py starts one.
func TestLive(t *testing.T) {
	url, user, password := os.Getenv("LIVE_DCRAFT_URL"), os.Getenv("LIVE_DCRAFT_USER"), os.Getenv("LIVE_DCRAFT_PASSWORD")
	if url == "" {
		t.Skip("LIVE_DCRAFT_URL is not set")
	}
	ctx := context.Background()
	config := m{"url": url, "user": user, "password": password}
	tf := start(t, config)
	other, err := setup.Login(ctx, url, user, password) // somebody at the screen
	if err != nil {
		t.Fatal(err)
	}
	by := func(kind string, one any) {
		t.Helper()
		now, err := setup.Read(ctx, other)
		if err != nil {
			t.Fatal(err)
		}
		if err := (&setup.Applier{C: other, Now: now}).Save(ctx, kind, one, false); err != nil {
			t.Fatal(err)
		}
	}

	shop := m{"name": "tf shop", "type": "postgres", "settings": m{"host": "db.example.com", "port": 5432, "database_name": "shop", "username": "reader"},
		"secrets": m{"password": canary}, "secrets_version": 1}
	lake := m{"name": "tf copy", "type": "postgresql", "settings": m{"host": "copy.example.com", "port": 5432, "database_name": "copy", "schema_name": "public", "username": "writer"},
		"secrets": m{"password": canary}}
	tf.ok("dcraft_source.shop", shop, "create")
	tf.ok("dcraft_destination.lake", lake, "create")
	orders := m{"schema": "public", "table": "orders", "to_schema": "public", "to_table": "orders", "keys": []any{"id"}, "columns": []any{"id", "total"}, "rename": m{"total": "amount"}}
	people := m{"schema": "public", "table": "people", "to_schema": "public", "to_table": "people", "keys": []any{"id"}}
	link := m{"name": "tf link", "source": "tf shop", "destination": "tf copy", "state": "draft", "tables": []any{orders, people}, "mode": m{"copy": "follow", "on_breaking_change": "hold"}}
	tf.ok("dcraft_connection.link", link, "create")
	tf.ok("dcraft_column_tag.email", m{"table": "public.people", "column": "email", "tag": "personal", "kind": "email"}, "create")
	tf.ok("dcraft_table_rule.people", m{"table": "Public.People", "connection_name": "tf link", "person_key": "id"}, "create")
	tf.ok("dcraft_module.cost", m{"module": "cost", "enabled": true}, "create")
	tf.ok("dcraft_module.privacy", m{"module": "privacy", "enabled": true}, "create")
	tf.ok("dcraft_comparison.people", m{"connection_name": "tf link", "table": "public.people", "every_hours": 24}, "create")

	// Changes, one of them of a secret only.
	shop["settings"].(m)["port"] = 5433
	tf.ok("dcraft_source.shop", shop, "update")
	shop["secrets_version"] = 2
	tf.ok("dcraft_source.shop", shop, "update")
	shop["settings"].(m)["host"] = "db2.example.com" // the installation wants the login again, and gets it
	tf.ok("dcraft_source.shop", shop, "update")
	tf.ok("dcraft_comparison.people", m{"connection_name": "tf link", "table": "public.people", "every_hours": 12}, "update")
	link["tables"] = []any{orders}
	tf.ok("dcraft_connection.link", link, "update")
	tf.ok("dcraft_table_rule.people", m{"table": "Public.People", "connection_name": "tf link", "retention_days": 30}, "update")

	// Somebody changes things at the screen: the next plan shows it, and apply takes it back.
	by(setup.KindSource, setup.System{Name: "tf shop", Type: "postgres", Settings: map[string]any{"database_name": "other"}})
	by(setup.KindConnection, setup.Connection{Name: "tf link", Source: "tf shop", Destination: "tf copy", Mode: &setup.Mode{Copy: "follow"},
		Tables: []setup.Table{{Schema: "public", Table: "orders", ToSchema: "public", ToTable: "orders", Keys: []string{"id"}}, {Schema: "public", Table: "extra", ToSchema: "public", ToTable: "extra", Keys: []string{"id"}}}})
	tf2 := start(t, config)
	tf2.state = tf.state
	for address, config := range map[string]m{"dcraft_source.shop": shop, "dcraft_connection.link": link} {
		tf2.refresh(address)
		if next := tf2.next(address, config); next != "update" {
			t.Errorf("%s was changed by somebody, and the plan says %s", address, next)
		}
		tf2.ok(address, config, "update")
	}
	now, err := setup.Read(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := now.Find(setup.KindConnection, "tf link")
	if c := got.(setup.Connection); len(c.Tables) != 1 || len(c.Tables[0].Columns) != 2 || c.Mode == nil || c.Mode.OnBreakingChange != "hold" {
		t.Errorf("the connection is not as the configuration says: %+v", c)
	}

	// What is there already is not taken over silently, but can be taken over.
	tf3 := start(t, config)
	if _, bad := tf3.apply("dcraft_source.again", shop); !strings.Contains(bad, "terraform import dcraft_source.NAME") {
		t.Error("a source that is there was created again:", bad)
	}
	for address, id := range map[string]string{"dcraft_source.shop": "tf shop", "dcraft_connection.link": "tf link", "dcraft_module.cost": "cost",
		"dcraft_table_rule.people": "public.people", "dcraft_column_tag.email": "public.people.email", "dcraft_comparison.people": "tf link/public.people"} {
		if bad := tf3.load(address, id); bad != "" {
			t.Error(bad)
		}
	}
	if next := tf3.next("dcraft_connection.link", link); next != "nothing" {
		t.Errorf("after the import the plan says %s:\n%s", next, tf3.state["dcraft_connection.link"].value)
	}
	if bad := tf3.load("dcraft_source.none", "nobody"); !strings.Contains(bad, "There are:") || !strings.Contains(bad, "tf shop") {
		t.Error(bad)
	}

	// Mistakes.
	if _, bad := tf2.apply("dcraft_connection.wrong", m{"name": "tf wrong", "source": "nobody", "destination": "tf copy"}); !strings.Contains(bad, `no source "nobody"`) {
		t.Error(bad)
	}
	// A connection that runs is paused before it is deleted.
	started := m{"name": "tf started", "source": "tf shop", "destination": "tf copy", "state": "running", "tables": []any{people}}
	tf2.ok("dcraft_connection.started", started, "create")
	tf2.ok("dcraft_connection.started", nil, "delete")
	// When only the start fails, the connection is there, and Terraform has to know it.
	to, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	pass := httputil.NewSingleHostReverseProxy(to)
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/activate") {
			http.Error(w, "no", http.StatusBadGateway)
			return
		}
		pass.ServeHTTP(w, r)
	}))
	defer broken.Close()
	tf4 := start(t, m{"url": broken.URL, "user": user, "password": password})
	if _, bad := tf4.apply("dcraft_connection.started", started); !strings.Contains(bad, "was saved but does not run") {
		t.Error(bad)
	}
	if tf4.state["dcraft_connection.started"] == nil {
		t.Error("a connection that was created is not in the state")
	} else {
		tf4.ok("dcraft_connection.started", nil, "delete")
	}
	if _, bad := tf2.apply("dcraft_source.shop", nil); bad == "" { // its connection is still there
		t.Error("a source was deleted while a connection uses it")
	} else if tf2.state["dcraft_source.shop"] == nil {
		t.Error("the source was forgotten although it is still there")
	}

	for _, tf := range []*terraform{tf, tf2, tf3} {
		for address, one := range tf.state {
			if strings.Contains(fmt.Sprint(one.value)+string(one.private), canary) {
				t.Errorf("the state of %s holds a secret", address)
			}
		}
	}
	for _, address := range []string{"dcraft_comparison.people", "dcraft_table_rule.people", "dcraft_column_tag.email", "dcraft_module.cost", "dcraft_module.privacy",
		"dcraft_connection.link", "dcraft_source.shop", "dcraft_destination.lake"} {
		tf2.ok(address, nil, "delete")
	}
	if now, err = setup.Read(ctx, other); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{setup.KindSource, setup.KindDestination, setup.KindConnection, setup.KindComparison} {
		if names := now.Names(kind); strings.Contains(names, "tf ") {
			t.Errorf("still there: %s %s", kind, names)
		}
	}
	// Gone at the screen: refresh forgets it, and the next plan makes it again.
	tf3.refresh("dcraft_source.shop")
	if tf3.state["dcraft_source.shop"] == nil {
		t.Error("the state of another minute is not read again") // the first reading is still fresh
	}
}
