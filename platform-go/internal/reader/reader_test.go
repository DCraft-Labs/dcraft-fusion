package reader

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/keys"
)

const token = "rk_reader-for-tests"

// world is an engine and a control plane.
type world struct {
	sql      string
	seen     []http.Header
	paths    []string
	asked    int
	page     string // of the second answer
	open     map[string][]byte
	withdraw bool
}

func (w *world) engine() http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.seen, w.paths = append(w.seen, r.Header.Clone()), append(w.paths, r.URL.RequestURI())
		if r.Method == http.MethodPost {
			sql, _ := io.ReadAll(r.Body)
			w.sql = string(sql)
			_, _ = fmt.Fprintf(rw, `{"id":"q1","infoUri":"http://%[1]s/ui/q1","nextUri":"http://%[1]s/v1/statement/queued/q1/s/1","stats":{"n":1.50}}`, r.Host)
			return
		}
		_, _ = io.WriteString(rw, w.page)
	})
}

func (w *world) plane() http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Token  string   `json:"token"`
			IDs    []string `json:"ids"`
			Values []string `json:"values"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Token != token || w.withdraw {
			rw.WriteHeader(http.StatusForbidden)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/keys/hashes") {
			out := []string{}
			for _, v := range in.Values {
				out = append(out, keys.HashWith([]byte("k"), v))
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"hashes": out})
			return
		}
		w.asked++
		found := map[string][]byte{}
		for _, id := range in.IDs {
			if k, ok := w.open[id]; ok {
				found[id] = k
			}
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"keys": found})
	})
}

func call(t *testing.T, h http.Handler, method, target, body string, headers ...string) (int, string) {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code, rec.Body.String()
}

func next(t *testing.T, body string) string {
	t.Helper()
	var page struct {
		Next string `json:"nextUri"`
	}
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return page.Next
}

func TestAResultIsOpenedForAnApprovedReader(t *testing.T) {
	id, secret := bytes.Repeat([]byte{7}, 16), bytes.Repeat([]byte{9}, 32)
	k, _ := keys.NewKey(id, secret)
	gone, _ := keys.NewKey(bytes.Repeat([]byte{8}, 16), secret)
	mail := k.Seal(`Zoë "日本"`)
	w := &world{open: map[string][]byte{hex.EncodeToString(id): secret}}
	w.page = `{"id":"q1","data":[["` + mail + `",1.10,"` + gone.Seal("x") + `","a \"` + mail + `\" b",12345678901234567890],[["` + mail + `"],{"k":"` + mail + `"}]]}`
	engine, plane := httptest.NewServer(w.engine()), httptest.NewServer(w.plane())
	defer engine.Close()
	defer plane.Close()
	p, err := New(cp.New(plane.URL, "x"), engine.URL, "a secret of the installation")
	if err != nil {
		t.Fatal(err)
	}
	code, body := call(t, p, "POST", "http://reader.example/v1/statement", `SELECT mail FROM t WHERE mail_hash = DCRAFT_HASH( 'o''x' ) AND a = 'dcraft_hash'`,
		"X-Trino-Extra-Credential", "other=1, dcraft.reader="+token, "X-Trino-Query-Data-Encoding", "json+zstd", "X-Trino-User", "anna")
	if code != 200 || w.sql != `SELECT mail FROM t WHERE mail_hash = '`+keys.HashWith([]byte("k"), "o'x")+`' AND a = 'dcraft_hash'` {
		t.Fatalf("%d %s\n%s", code, body, w.sql)
	}
	head := w.seen[0]
	if head.Get("X-Trino-Extra-Credential") != "other=1" || head.Get("X-Trino-Query-Data-Encoding") != "" || head.Get("X-Trino-User") != "anna" {
		t.Fatalf("headers for the engine: %v", head)
	}
	link := next(t, body)
	if !strings.HasPrefix(link, "http://reader.example/v1/statement/queued/q1/s/1?dcraft_reader=q1.") || strings.Contains(link, token) || !strings.Contains(body, `"n":1.50`) {
		t.Fatalf("next page: %s", body)
	}
	if _, tls := call(t, p, "POST", "http://reader.example/v1/statement", "SELECT 1", "X-Forwarded-Proto", "https"); next(t, tls) != "https://reader.example/v1/statement/queued/q1/s/1" {
		t.Fatalf("behind TLS: %s", tls)
	}
	if h := w.seen[1]; h.Get("X-Forwarded-Proto") != "" || h.Get("X-Forwarded-For") != "" {
		t.Fatalf("Trino refuses these headers: %v", h)
	}
	code, body = call(t, p, "GET", link, "")
	want := `{"id":"q1","data":[["Zoë \"日本\"",1.10,null,"a \"` + mail + `\" b",12345678901234567890],[["Zoë \"日本\""],{"k":"Zoë \"日本\""}]]}`
	if code != 200 || body != want {
		t.Fatalf("%d\n%s\n%s", code, body, want)
	}
	if strings.Contains(strings.Join(w.paths, " "), "dcraft") {
		t.Fatalf("the engine saw our parameter: %v", w.paths)
	}
	if _, _ = call(t, p, "GET", link, ""); w.asked != 1 {
		t.Fatalf("asked %d times for the same keys", w.asked)
	}
	// Without a token, with one for another query, and with a changed one the result stays encrypted.
	for _, other := range []string{"http://r/v1/statement/queued/q1/s/1", strings.Replace(link, "queued/q1", "queued/q2", 1), link[:len(link)-4] + "AAAA"} {
		if _, body = call(t, p, "GET", other, ""); body != w.page {
			t.Errorf("%s was opened: %s", other, body)
		}
	}
}

func TestAReaderWithoutTheRightGetsNothing(t *testing.T) {
	w := &world{withdraw: true}
	engine, plane := httptest.NewServer(w.engine()), httptest.NewServer(w.plane())
	defer engine.Close()
	defer plane.Close()
	p, _ := New(cp.New(plane.URL, "x"), engine.URL, "s")
	code, body := call(t, p, "POST", "http://r/v1/statement", "SELECT 1", "X-Trino-Extra-Credential", "dcraft.reader="+token)
	if code != 403 || !strings.Contains(body, refusedText) || len(w.paths) != 0 {
		t.Fatalf("%d %s, the engine got %v", code, body, w.paths)
	}
	if code, _ = call(t, p, "GET", "http://r/ui/", ""); code != 404 {
		t.Fatalf("another path: %d", code)
	}
	plane.Close()
	if code, _ = call(t, p, "POST", "http://r/v1/statement", "SELECT 1", "X-Trino-Extra-Credential", "dcraft.reader="+token); code != 503 {
		t.Fatalf("without the control plane: %d", code)
	}
}

func BenchmarkOpen(b *testing.B) {
	id, secret := bytes.Repeat([]byte{7}, 16), bytes.Repeat([]byte{9}, 32)
	k, _ := keys.NewKey(id, secret)
	w := &world{open: map[string][]byte{hex.EncodeToString(id): secret}}
	plane := httptest.NewServer(w.plane())
	defer plane.Close()
	p, _ := New(cp.New(plane.URL, "x"), "http://e", "s")
	var page bytes.Buffer
	for range 10_000 {
		fmt.Fprintf(&page, `["%s",12],`, k.Seal("anna@example.test"))
	}
	b.SetBytes(int64(page.Len()))
	for b.Loop() {
		if _, err := p.open(b.Context(), token, page.Bytes()); err != nil {
			b.Fatal(err)
		}
	}
}
