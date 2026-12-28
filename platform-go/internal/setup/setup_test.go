package setup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const canary = "canary-secret-71"

func noEnv(string) (string, bool) { return "", false }

func empty0() *State {
	return &State{ids: map[string]string{}, tables: map[string]string{}, status: map[string]string{}, secrets: map[string]map[string]bool{}, types: map[string]*Connector{}}
}

func TestAddress(t *testing.T) {
	for in, want := range map[string]string{"https://a.example/": "https://a.example", "https://a.example/api/v1": "https://a.example",
		"http://localhost:8000": "http://localhost:8000", "http://127.0.0.1:1": "http://127.0.0.1:1", "http://a.example": "", "a.example": "",
		"https://u:p@a.example": "", "ftp://a": "", "http://localhost.example.com": "", "": ""} {
		got, err := Address(in, false)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	if got, err := Address("http://a.example", true); err != nil || got != "http://a.example" {
		t.Error(got, err)
	}
}

func TestASessionIsRenewedOnceAndNeverSentElsewhere(t *testing.T) {
	var other int
	thief := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { other++ }))
	defer thief.Close()
	renewed := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/auth/refresh":
			renewed++
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "new"})
		case r.URL.Path == "/api/v1/away":
			http.Redirect(w, r, thief.URL, http.StatusTemporaryRedirect)
		case r.Header.Get("Authorization") != "Bearer new":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/v1/bad":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"detail":[{"loc":["body","settings","port"],"msg":"must be a number","input":"` + canary + `"}]}`))
		case r.URL.Path == "/api/v1/broken":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"` + canary + `"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	c := New(Session{URL: srv.URL, Access: "old", Refresh: "r"})
	kept := ""
	c.Changed = func(s Session) { kept = s.Access + s.Refresh }
	var got struct{ OK bool }
	if err := c.Do(context.Background(), http.MethodGet, "/x", nil, &got); err != nil || !got.OK || renewed != 1 || kept != "newr" {
		t.Fatal(err, got, renewed, kept)
	}
	err := c.Do(context.Background(), http.MethodPost, "/bad", map[string]string{"password": canary}, nil)
	if err == nil || err.Error() != "settings.port: must be a number" {
		t.Error(err)
	}
	if err = c.Do(context.Background(), http.MethodGet, "/broken", nil, nil); err == nil || strings.Contains(err.Error(), canary) {
		t.Error("an inner error was shown")
	}
	if err = c.Do(context.Background(), http.MethodGet, "/away", nil, nil); err == nil || other != 0 {
		t.Error("the token followed a redirect", err)
	}
}

func TestSecretsStayOutOfFiles(t *testing.T) {
	in := &Installation{Sources: []System{{Name: "My shop", Type: "mysql", Settings: map[string]any{"host": "h", "password": hidden,
		"token_url": "https://a/token", "ssl_config": map[string]any{"client": "-----BEGIN PRIVATE KEY-----\n" + canary}, "uri": "postgresql://u:" + canary + "@h/d",
		"config": map[string]any{"servers": []any{map[string]any{"api_key": canary}}}}}}}
	dir := t.TempDir()
	_, needed, err := Write(dir, in, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "sources", "My-shop.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, canary) || strings.Contains(text, hidden) || !strings.Contains(text, "https://a/token") || !strings.Contains(text, "${DCRAFT_SOURCE_MY_SHOP_PASSWORD}") {
		t.Error("the file is wrong")
	}
	if len(needed) != 4 {
		t.Error(needed)
	}
	back, err := Load(dir)
	if err != nil || len(back.Sources) != 1 {
		t.Fatal(err)
	}
	if back.Comparisons != nil {
		t.Error("a part that could not be read must not look empty")
	}
}

func TestASecretInAFileIsRefusedWithoutShowingIt(t *testing.T) {
	now := empty0()
	now.secrets["source/odd"] = map[string]bool{"pin": true}
	for path, s := range map[string]map[string]any{"password": {"password": canary}, "pin": {"pin": canary}, "config.api_key": {"config": map[string]any{"api_key": canary}},
		"url": {"url": "redis://:" + canary + "@h"}} {
		_, err := Compare(&Installation{Sources: []System{{"n", "odd", s}}}, now, Options{Env: noEnv})
		if err == nil || !strings.Contains(err.Error(), " in "+path) || strings.Contains(err.Error(), canary) {
			t.Error(path, "was not refused as it should")
		}
	}
	_, err := Compare(&Installation{Sources: []System{{"n", "odd", map[string]any{"pin": "${A}", "x": "${B}"}}}}, now, Options{Env: noEnv})
	if err == nil || !strings.Contains(err.Error(), "A, B") {
		t.Error(err)
	}
}

func TestPlan(t *testing.T) {
	now := empty0()
	now.Sources = []System{{"s", "postgres", map[string]any{"host": "a", "port": int64(1), "password": hidden, "only": "here"}}, {"old", "mysql", nil}}
	now.Destinations = []System{{"d", "iceberg", nil}}
	now.Connections = []Connection{{Name: "c", Source: "s", Destination: "d", State: Draft, Tables: []Table{{Schema: "p", Table: "a", ToSchema: "p", ToTable: "a"}, {Schema: "p", Table: "b", ToTable: "b"}}},
		{Name: "gone", Source: "old", Destination: "d", State: Running}}
	now.status["gone"] = "active"
	now.Modules = []Module{{"cost", true, map[string]any{"price": 5.0}}}
	want := &Installation{
		Sources:     []System{{"s", "postgres", map[string]any{"host": "b", "port": 1, "password": "${P}"}}},
		Connections: []Connection{{Name: "c", Source: "s", Destination: "d", State: Paused, Tables: []Table{{Schema: "p", Table: "a", ToTable: "x", Steps: map[string]any{"transforms": []any{}}}}}},
		Modules:     []Module{{"cost", true, nil}},
	}
	p, err := Compare(want, now, Options{Env: noEnv})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Changes) != 2 || len(p.Changes[0].Fields) != 1 || p.Changes[0].Fields[0].Field != "host" || p.Changes[1].String() != "~ connection c\n    table p.a.to_table: a -> x" {
		t.Error(p.Changes)
	}
	if len(p.Notes) != 3 {
		t.Error(p.Notes)
	}
	p, err = Compare(want, now, Options{Env: noEnv, Delete: true})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range p.Changes {
		order = append(order, c.Action+" "+c.Kind)
	}
	if strings.Join(order, ",") != "change source,change connection,delete connection,delete source" {
		t.Error(order)
	}
	if b := p.Blocked(); len(b) != 1 || !strings.Contains(b[0], "Pause it") {
		t.Error(b)
	}
	if _, err = Compare(want, now, Options{Env: noEnv, Secrets: true}); err == nil {
		t.Error("a secret that is not there must be reported before anything is changed")
	}
}

func TestFilesWithMistakes(t *testing.T) {
	for name, text := range map[string]string{"unknown field": "name: a\ntype: b\nsetings: {}\n", "no type": "name: a\n"} {
		dir := t.TempDir()
		_ = os.Mkdir(filepath.Join(dir, "sources"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "sources", "a.yaml"), []byte(text), 0o600)
		if _, err := Load(dir); err == nil {
			t.Error(name)
		}
	}
	if _, err := Load(t.TempDir() + "/none"); err == nil {
		t.Error("a missing folder must not look like an empty installation")
	}
}

func TestMarkdownCannotBreakItsTable(t *testing.T) {
	out := Markdown(&Plan{Changes: []Change{{Kind: "source", Name: "a|b\n<img src=x>", Action: Create}}}, nil)
	if strings.Contains(out, "<img") || !strings.Contains(out, `a\|b &lt;img`) {
		t.Error(out)
	}
}
