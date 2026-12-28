package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/opensearch/fake"
	_ "dcraft/platform/internal/connect/pgvector"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/worker"
)

func TestJobs(t *testing.T) {
	f := fake.New()
	server := httptest.NewServer(f)
	defer server.Close()
	w := newWorld(t, "opensearch", connect.Settings{"url": server.URL, "auth": "none"}, f.Refresh)
	f.Add("theirs", "one", map[string]any{"body": "call 212-555-0143", "acl": []any{"anyone"}, "meta": map[string]any{"src": "1"}})
	f.Add("theirs", "dan@example.com", map[string]any{"body": "fine", "acl": []any{"u/Ann", "u/Eve"}, "meta": map[string]any{"src": "2"}})
	f.Add("theirs", "three", map[string]any{"body": "fine", "meta": map[string]any{"src": "77"}})
	w.x.Settings["change_model"] = false

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	about := map[string]any{}
	_ = json.Unmarshal(raw(w.x), &about)
	question := func(id, text, mail string, docs ...string) map[string]any {
		return map[string]any{"question_id": id, "question": text, "email": mail, "documents": docs}
	}
	quality := map[string]any{"questions": []any{question("q1", "bbbb", "ann@example.com", "2"), question("q2", "bbbb", "bob@example.com", "2", "3"),
		question("q3", "bbbb", "eve@example.com", "2")}}
	for k, v := range about {
		quality[k] = v
	}
	answers := map[string]any{
		"/search/jobs/quality/quality":  quality,
		"/search/jobs/count/collection": w.x,
		"/search/jobs/leaks/scan": map[string]any{"connector_type": "opensearch", "settings": w.x.Settings, "most": 100, "compare": w.x,
			"mapping": map[string]any{"collection": "theirs", "text_fields": []string{"body"}, "rights_fields": []string{"acl"}, "document_field": "meta.src"}},
	}
	results, failed := map[string]json.RawMessage{}, map[string]string{}
	queue := []string{"quality", "count", "leaks", "gone"}
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	back := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal")
		switch {
		case path == "/platform/jobs/claim":
			if len(queue) == 0 {
				_, _ = rw.Write([]byte("null"))
				stop()
				return
			}
			id := queue[0]
			queue = queue[1:]
			kind := "search_" + id
			if id == "gone" {
				kind = "search_remove"
			}
			_ = json.NewEncoder(rw).Encode(contract.Job{ID: id, Kind: kind, Attempt: 1})
		case strings.HasSuffix(path, "/finish"):
			var in struct {
				OK     bool            `json:"ok"`
				Result json.RawMessage `json:"result"`
				Error  string          `json:"error"`
				Retry  bool            `json:"retry"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			id := strings.Split(path, "/")[3]
			results[id] = in.Result
			if !in.OK {
				failed[id] = fmt.Sprintf("%s (again: %v)", in.Error, in.Retry)
			}
			rw.WriteHeader(http.StatusNoContent)
		default:
			a, ok := answers[path]
			if !ok {
				rw.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(rw).Encode(a)
		}
	}))
	defer back.Close()
	client := cp.New(back.URL, "worker")
	jobs := &worker.Worker{CP: client, Name: "t", Lease: time.Minute, Idle: 10 * time.Millisecond}
	w.s.Jobs(jobs, client)
	if err := jobs.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(failed) != 1 || !strings.Contains(failed["gone"], "not there any more (again: false)") {
		t.Fatal(failed)
	}
	var q struct{ Now, Next *Quality }
	_ = json.Unmarshal(results["quality"], &q)
	if q.Next != nil || q.Now.Found != 2 || q.Now.Hits != 2 || q.Now.Expected != 4 || q.Now.Each[0].Rank != 1 || q.Now.Each[2].Note == "" {
		t.Fatalf("%s", results["quality"])
	}
	if !strings.Contains(string(results["count"]), `"documents":3`) {
		t.Fatalf("%s", results["count"])
	}
	var l Leaks
	_ = json.Unmarshal(results["leaks"], &l)
	if l.Looked != 3 || l.Personal.Count != 1 || l.Kinds["phone"] != 1 || l.NoRights.Count != 1 || l.Gone.Count != 1 || l.Gone.IDs[0] != "three" ||
		!l.SameNames || l.Compared != 3 || l.RightsCompared != 2 {
		t.Fatalf("%s", results["leaks"])
	}
	// "u/Eve" is not at the source, and the ID of that entry is a mail address.
	if l.Wider.Count != 1 || strings.Contains(string(results["leaks"]), "dan@") || strings.Contains(string(results["leaks"]), "212") {
		t.Fatalf("%s", results["leaks"])
	}
	if p := f.Problems(); p != "" {
		t.Fatal(p)
	}
}

// The way LangChain keeps documents in PostgreSQL: the fields are inside of a JSON column.
func TestLeaksInPostgres(t *testing.T) {
	var login connect.Settings
	if json.Unmarshal([]byte(os.Getenv("PGVECTOR_TEST")), &login) != nil {
		t.Skip("PGVECTOR_TEST is not set")
	}
	ctx := context.Background()
	db, err := pgx.Connect(ctx, fmt.Sprintf("host=%s port=%v user=%s password=%s dbname=%s sslmode=disable", login["host"], login["port"], login["user"], login["password"], login["database"]))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	if _, err := db.Exec(ctx, `DROP TABLE IF EXISTS "their docs"; CREATE TABLE "their docs" (id uuid DEFAULT gen_random_uuid(), document text, cmetadata jsonb);
		INSERT INTO "their docs" (document, cmetadata) SELECT 'mail ann' || n || '@example.com', jsonb_build_object('source', n, 'who', 'a,b') FROM generate_series(1, 50) n;
		INSERT INTO "their docs" (document, cmetadata) VALUES ('fine', '{}')`); err != nil {
		t.Fatal(err)
	}
	s := New(nil, &Catalog{}, nil)
	scan := Scan{Store: "pgvector", Settings: login, Most: 1000, Where: vectors.Outside{Collection: "their docs", ID: "id", Text: []string{"document"}, Rights: []string{"cmetadata.who"}, Document: "cmetadata.source"}}
	l, err := s.Leaks(ctx, scan)
	if err != nil || l.Looked != 51 || l.Total != 51 || !l.Random || l.Personal.Count != 50 || l.NoRights.Count != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	scan.Most = 10
	if l, err = s.Leaks(ctx, scan); err != nil || l.Looked != 10 {
		t.Fatalf("%+v %v", l, err)
	}
	scan.Where.Text = []string{"missing"}
	if _, err = s.Leaks(ctx, scan); err == nil {
		t.Fatal("a column that is not there")
	}
}

func TestLeaksInQdrant(t *testing.T) {
	at := os.Getenv("QDRANT_TEST")
	if at == "" {
		t.Skip("QDRANT_TEST is not set")
	}
	ctx := context.Background()
	api, err := vectors.NewAPI("Qdrant", at, true, http.Header{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path string, in any) {
		if _, err := api.Do(ctx, method, "/collections/theirs"+path, url.Values{"wait": {"true"}}, in, nil); err != nil && method != http.MethodDelete {
			t.Fatal(err)
		}
	}
	do(http.MethodDelete, "", nil)
	do(http.MethodPut, "", map[string]any{"vectors": map[string]any{"size": 2, "distance": "Dot"}})
	var points []any
	for i := range 40 {
		points = append(points, map[string]any{"id": i, "vector": []int{1, i}, "payload": map[string]any{"page_content": "x", "metadata": map[string]any{"source": i}}})
	}
	do(http.MethodPut, "/points", map[string]any{"points": points})
	defer do(http.MethodDelete, "", nil)
	s := New(nil, &Catalog{}, nil)
	l, err := s.Leaks(ctx, Scan{Store: "qdrant", Settings: connect.Settings{"url": at, "allow_http": true}, Most: 30,
		Where: vectors.Outside{Collection: "theirs", Text: []string{"page_content"}, Rights: []string{"metadata.acl"}, Document: "metadata.source"}})
	if err != nil || l.Looked != 30 || l.Total != 40 || !l.Random || l.NoRights.Count != 30 || slices.Contains(l.NoRights.IDs, "") {
		t.Fatalf("%+v %v", l, err)
	}
}
