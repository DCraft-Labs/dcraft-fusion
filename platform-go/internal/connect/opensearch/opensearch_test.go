package opensearch

import (
	"context"
	"net/http"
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

// Need a server that may be changed: OPENSEARCH_TEST=http://127.0.0.1:19200, ELASTICSEARCH_TEST likewise.
func TestOpenSearch(t *testing.T)    { live(t, openSearch, os.Getenv("OPENSEARCH_TEST")) }
func TestElasticsearch(t *testing.T) { live(t, elasticsearch, os.Getenv("ELASTICSEARCH_TEST")) }

func live(t *testing.T, kind *Kind, at string) {
	if at == "" {
		t.Skip("no server is named")
	}
	ctx, e := context.Background(), storetest.NewEmbeds(t)
	api, err := vectors.NewAPI(kind.Title, at, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, table := range storetest.Tables {
		names = append(names, table, vectors.RecordsOf(table))
	}
	for _, table := range searchtest.Tables {
		names = append(names, table, table+"__"+searchtest.Copy, vectors.RecordsOf(table), vectors.RecordsOf(table+"__"+searchtest.Copy))
	}
	for _, schema := range []string{storetest.Schema, strings.ToLower(storetest.Schema), searchtest.Schema, strings.ToLower(searchtest.Schema)} {
		for _, table := range names {
			if _, err := api.Do(ctx, http.MethodDelete, "/"+name(schema+"."+table), nil, nil, nil); err != nil && vectors.Status(err) != http.StatusNotFound {
				t.Fatal(err)
			}
		}
	}
	var source any = true
	if kind == elasticsearch { // it leaves embeddings out of its answers unless it is asked for them
		source = object{"exclude_vectors": false}
	}
	storetest.Run(t, e, connect.Settings{"url": at, "auth": "none"}, func(s connect.Settings) (connect.Destination, error) { return vectors.New(ctx, s, kind.Open) }, func(table string) (out []storetest.Found) {
		index := "/" + name(storetest.Schema+"."+table)
		if _, err := api.Do(ctx, http.MethodPost, index+"/_refresh", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Hits struct {
				Hits []struct {
					Source map[string]any `json:"_source"`
				} `json:"hits"`
			} `json:"hits"`
		}
		if _, err := api.Do(ctx, http.MethodPost, index+"/_search", nil, object{"size": 100, "_source": source}, &got); err != nil {
			t.Fatal(err)
		}
		for _, h := range got.Hits.Hits {
			if v, _ := h.Source[vectors.FieldVector].([]any); len(v) != storetest.Dims {
				t.Fatal("a change of rights lost the embedding")
			}
			f := storetest.Found{Text: h.Source[vectors.FieldText].(string), Owner: h.Source["owner"].(string)}
			f.Readers, f.Limited = storetest.List(h.Source[vectors.FieldReaders], ""), storetest.List(h.Source[vectors.FieldLimited], "")
			out = append(out, f)
		}
		return out
	})
	later := func() { time.Sleep(1200 * time.Millisecond) }
	searchtest.Run(t, e, connect.Settings{"url": at, "auth": "none"}, kind.Open, later)
	searchtest.Forms(t, e, connect.Settings{"url": at, "auth": "none"}, kind.Open, later)
}

func TestNames(t *testing.T) {
	seen := map[string]bool{}
	for _, n := range []string{"Shop.Files", "shop.files", "_x", "-x", ".x", "a b", "a_b"} {
		got := name(n)
		if seen[got] || got != strings.ToLower(got) || strings.ContainsAny(got[:1], "_-.") || strings.Contains(got, " ") {
			t.Fatalf("%q became %q", n, got)
		}
		seen[got] = true
	}
}
