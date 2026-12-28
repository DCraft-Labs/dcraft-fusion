package erase

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dcraft/platform/internal/lake/laketest"
)

// Another branch can use the table's files under another name, or under another id.
func TestNessieBranchesThatShareFiles(t *testing.T) {
	w := laketest.New(t, 2)
	job := newTask(t, w, func() {})
	name, place := job.table.Identifier(), job.table.Metadata().Location()
	entry := func(id, location string, name ...string) map[string]any {
		return map[string]any{"type": "ICEBERG_TABLE", "name": map[string]any{"elements": name}, "contentId": id,
			"content": map[string]any{"metadataLocation": location}}
	}
	ours := entry("1", place+"/metadata/2.json", name...)
	other := entry("2", place+"-2/metadata/1.json", "s", "other")
	for what, c := range map[string]struct {
		dev  map[string]any
		want string
	}{
		"unrelated":  {entry("3", place+"-2/metadata/1.json", "s", "x"), ""},
		"same name":  {entry("3", "s3://else/metadata/1.json", name...), "dev"},
		"renamed":    {entry("1", "s3://else/metadata/1.json", "s", "renamed"), "dev (s.renamed)"},
		"registered": {entry("3", place+"/metadata/1.json", "s", "again"), "dev (s.again)"},
		"no id":      {entry("", "s3://else/metadata/1.json", "s", "x"), "without its id"},
	} {
		t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
		srv := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, in *http.Request) {
			var answer any
			switch in.URL.Path {
			case "/api/v2/trees/-":
				answer = map[string]any{"reference": map[string]any{"name": "main"}}
			case "/api/v2/trees":
				answer = map[string]any{"hasMore": false, "references": []any{map[string]any{"name": "main"}, map[string]any{"name": "dev"}}}
			case "/api/v2/trees/main/entries":
				answer = map[string]any{"hasMore": false, "entries": []any{ours, other}}
			case "/api/v2/trees/dev/entries": // what matters is on the second page
				answer = map[string]any{"hasMore": true, "token": "a", "entries": []any{map[string]any{"type": "NAMESPACE"}}}
				if in.URL.Query().Get("page-token") == "a" {
					answer = map[string]any{"hasMore": false, "entries": []any{c.dev}}
				}
			default:
				http.NotFound(out, in)
				return
			}
			_ = json.NewEncoder(out).Encode(answer)
		}))
		job.table.Settings.Catalog, job.table.Settings.URI = "nessie", srv.URL+"/iceberg/"
		n, err := job.refuseNessieRefs(context.Background())
		srv.Close()
		if c.want == "" && (err != nil || n != 1) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %d, %v", what, n, err)
		}
	}
}
