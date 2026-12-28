package reader

// Against a real Trino, or a QueryFlux; READER_TEST_ENGINE=duckdb asks it for DuckDB:
//   READER_TEST_TRINO=http://127.0.0.1:28080 go test ./internal/reader -run Live

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/keys"
)

func run(t *testing.T, address, sql, reader string) (rows [][]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, address+statement, strings.NewReader(sql))
	req.Header.Set("X-Trino-User", "tester")
	req.Header.Set("X-Engine", os.Getenv("READER_TEST_ENGINE"))
	if reader != "" {
		req.Header.Set(credHeader, credential+"="+reader)
	}
	for req != nil {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		var page struct {
			Next  string          `json:"nextUri"`
			Data  [][]any         `json:"data"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(raw, &page); err != nil || page.Error != nil || res.StatusCode != 200 {
			t.Fatalf("%s: %d %.600s", sql, res.StatusCode, raw)
		}
		rows = append(rows, page.Data...)
		if req = nil; page.Next != "" {
			if !strings.HasPrefix(page.Next, address) {
				t.Fatalf("the next page is somewhere else: %s, not %s", page.Next, address)
			}
			req, _ = http.NewRequest(http.MethodGet, page.Next, nil)
			req.Header.Set("X-Trino-User", "tester")
		}
	}
	return rows
}

func TestLiveTrino(t *testing.T) {
	engine := os.Getenv("READER_TEST_TRINO")
	if engine == "" {
		t.Skip("READER_TEST_TRINO is not set")
	}
	id, secret := bytes.Repeat([]byte{7}, 16), bytes.Repeat([]byte{9}, 32)
	k, _ := keys.NewKey(id, secret)
	w := &world{open: map[string][]byte{hex.EncodeToString(id): secret}}
	plane := httptest.NewServer(w.plane())
	defer plane.Close()
	p, err := New(cp.New(plane.URL, "x"), engine, "s")
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(p)
	defer proxy.Close()
	people := "(VALUES (1, '" + k.Seal("anna") + "', '" + keys.HashWith([]byte("k"), "anna") + "'), (2, '" + k.Seal("ben") + "', '" + keys.HashWith([]byte("k"), "ben") +
		"')) AS t(id, name, name_hash)"
	rows := run(t, proxy.URL, "SELECT id, name, ARRAY[name] FROM "+people+" WHERE name_hash = dcraft_hash('anna')", token)
	// QueryFlux gives a list of DuckDB as one text. Values inside a longer text stay encrypted.
	inList := os.Getenv("READER_TEST_ENGINE") == "duckdb" || strings.Contains(fmt.Sprint(rows[0][2]), "anna")
	if len(rows) != 1 || rows[0][1] != "anna" || !inList {
		t.Fatalf("%v", rows)
	}
	if rows := run(t, proxy.URL, "SELECT name FROM "+people+" ORDER BY id", ""); len(rows) != 2 || !strings.HasPrefix(rows[0][0].(string), "dk1.") {
		t.Fatalf("without a token: %v", rows)
	}
}
