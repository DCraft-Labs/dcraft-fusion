package qdrant

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/searchtest"
	"dcraft/platform/internal/connect/vectors/storetest"
)

// Needs a server that may be changed: QDRANT_TEST=http://127.0.0.1:16333
func TestStore(t *testing.T) {
	at := os.Getenv("QDRANT_TEST")
	if at == "" {
		t.Skip("QDRANT_TEST is not set")
	}
	ctx, e := context.Background(), storetest.NewEmbeds(t)
	api, err := vectors.NewAPI("Qdrant", at, true, nil, nil)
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
			if _, err := api.Do(ctx, http.MethodDelete, path(schema+"."+table, ""), nil, nil, nil); err != nil && vectors.Status(err) != http.StatusNotFound {
				t.Fatal(err)
			}
		}
	}
	storetest.Run(t, e, connect.Settings{"url": at}, func(s connect.Settings) (connect.Destination, error) { return vectors.New(ctx, s, openStore) }, func(table string) (out []storetest.Found) {
		var got struct {
			Result struct {
				Points []point `json:"points"`
			} `json:"result"`
		}
		if _, err := api.Do(ctx, http.MethodPost, path(storetest.Schema+"."+table, "/points/scroll"), nil, object{"limit": 100, "with_payload": true}, &got); err != nil {
			t.Fatal(err)
		}
		for _, p := range got.Result.Points {
			f := storetest.Found{Text: p.Payload[vectors.FieldText].(string), Owner: p.Payload["owner"].(string)}
			f.Readers, f.Limited = storetest.List(p.Payload[vectors.FieldReaders], ""), storetest.List(p.Payload[vectors.FieldLimited], "")
			out = append(out, f)
		}
		return out
	})
	searchtest.Run(t, e, connect.Settings{"url": at}, openStore, nil)
	searchtest.Forms(t, e, connect.Settings{"url": at}, openStore, nil)
}

func TestNames(t *testing.T) {
	if a, b := name("a/b"), name("a_b"); a == b || strings.Contains(a, "/") {
		t.Fatal(a, b)
	}
	if k := key("a.b"); k != `"a.b"` {
		t.Fatal(k)
	}
}
