package shortcut

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// TestEnginesAgree runs the queries of gateway/queryflux/tests/engines_agree.py on a real Trino and a
// real DuckDB (AGREE_QUERIES: the file, AGREE_TRINO and AGREE_DUCKDB: addresses, AGREE_PASSWORD). Each one
// must give the same, or be refused because of its types. A wrong result that is let through is the only failure.
func TestEnginesAgree(t *testing.T) {
	raw, err := os.ReadFile(os.Getenv("AGREE_QUERIES"))
	if err != nil {
		t.Skip("needs both engines")
	}
	var in struct {
		Trino, DuckDB []string
		Queries       []struct{ Trino, DuckDB, Stays string }
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	duck := &Duck{URL: os.Getenv("AGREE_DUCKDB"), User: "queryflux", Password: os.Getenv("AGREE_PASSWORD"), HTTP: http.DefaultClient}
	for _, sql := range in.Trino {
		if _, err := onTrino(sql); err != nil && !strings.Contains(err.Error(), "already exists") {
			t.Fatal(err)
		}
	}
	for _, sql := range in.DuckDB {
		_, _ = duck.post(context.Background(), duck.URL+"/?default_format=JSONCompact", "text/plain", []byte(sql), true)
	}
	same := 0
	for _, q := range in.Queries {
		if q.Stays != "" {
			continue
		}
		want, err := onTrino(q.Trino)
		if err != nil {
			t.Logf("TRINO REFUSES %s: %v", q.Trino, err)
			if raw, err := duck.post(context.Background(), duck.URL+"/?default_format=JSONCompact", "text/plain", []byte(q.DuckDB), true); err == nil {
				t.Logf("  but DuckDB gives %.300s", raw)
			}
			continue
		}
		got, err := duck.run(context.Background(), q.DuckDB, want.Columns)
		var no refusal
		switch {
		case errors.As(err, &no):
			t.Logf("NOT MOVED %s: %v", q.Trino, err)
		case err != nil:
			t.Logf("BACK TO TRINO %s: %v", q.Trino, err)
		default:
			if why := difference(want.Rows, got.Rows); why != "" {
				t.Errorf("DIFFERENT %s: %s\n  Trino  %s\n  DuckDB %s", q.Trino, why, want.Rows, got.Rows)
				continue
			}
			same++
			if strings.Contains(q.Trino, "order by") && !bytes.Equal(bytes.Join(raws(want.Rows), nil), bytes.Join(raws(got.Rows), nil)) {
				t.Logf("OTHER ORDER %s\n  Trino  %s\n  DuckDB %s", q.Trino, want.Rows, got.Rows)
			}
		}
	}
	t.Logf("%d queries give the same", same)
}

func raws(in []json.RawMessage) [][]byte {
	out := make([][]byte, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

func onTrino(sql string) (*Result, error) {
	r, _ := http.NewRequest(http.MethodPost, os.Getenv("AGREE_TRINO")+"/v1/statement", strings.NewReader(sql))
	out := &Result{}
	for {
		r.Header.Set("X-Trino-User", "test")
		r.Header.Set("X-Trino-Catalog", "iceberg")
		r.Header.Set("X-Trino-Client-Capabilities", "PARAMETRIC_DATETIME")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			return nil, err
		}
		var p page
		err = json.NewDecoder(res.Body).Decode(&p)
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(p.Error) > 0 {
			var e struct{ Message string }
			_ = json.Unmarshal(p.Error, &e)
			return nil, errors.New(e.Message)
		}
		if len(p.Columns) > 0 {
			out.Columns = p.Columns
		}
		out.Rows = append(out.Rows, p.Data...)
		if p.NextURI == "" {
			return out, nil
		}
		time.Sleep(20 * time.Millisecond)
		r, _ = http.NewRequest(http.MethodGet, p.NextURI, nil)
	}
}
