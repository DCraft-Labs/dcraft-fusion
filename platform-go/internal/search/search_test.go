package search

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	_ "dcraft/platform/internal/connect/opensearch"
	"dcraft/platform/internal/connect/opensearch/fake"
	_ "dcraft/platform/internal/connect/qdrant"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/storetest"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

// signer is a small sign-in service.
type signer struct {
	*httptest.Server
	key  *rsa.PrivateKey
	id   string
	down bool
}

func newSigner(t *testing.T) *signer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &signer{key: key, id: "k1"}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/openid-configuration") {
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": s.URL, "jwks_uri": s.URL + "/keys"})
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &s.key.PublicKey, KeyID: s.id, Use: "sig", Algorithm: "RS256"}}})
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *signer) token(t *testing.T, more map[string]any) string {
	return s.sign(t, jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: s.key, KeyID: s.id}}, more)
}

func (s *signer) sign(t *testing.T, key jose.SigningKey, more map[string]any) string {
	t.Helper()
	claims := map[string]any{"iss": s.URL, "aud": "search", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
	maps.Copy(claims, more)
	maps.DeleteFunc(claims, func(_ string, v any) bool { return v == nil })
	with, err := jose.NewSigner(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(with).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestTokens(t *testing.T) {
	s := newSigner(t)
	other := newSigner(t)
	k := &Tokens{Issuer: s.URL, Audience: "search"}
	ctx := context.Background()
	if c, err := k.Check(ctx, "Bearer "+s.token(t, map[string]any{"sub": "u1"})); err != nil || c["sub"] != "u1" {
		t.Fatal(c, err)
	}
	none := "eyJhbGciOiJub25lIn0." + strings.Split(s.token(t, map[string]any{"sub": "u1"}), ".")[1] + "."
	for what, raw := range map[string]string{
		"no subject":     s.token(t, nil),
		"another issuer": s.token(t, map[string]any{"sub": "u1", "iss": "https://other"}),
		"for others":     s.token(t, map[string]any{"sub": "u1", "aud": "billing"}),
		"no audience":    s.token(t, map[string]any{"sub": "u1", "aud": nil}),
		"too old":        s.token(t, map[string]any{"sub": "u1", "exp": time.Now().Add(-time.Hour).Unix()}),
		"for ever":       s.token(t, map[string]any{"sub": "u1", "exp": nil}),
		"another key":    other.token(t, map[string]any{"sub": "u1", "iss": s.URL}),
		"not signed":     none,
		"shared secret":  s.sign(t, jose.SigningKey{Algorithm: jose.HS256, Key: []byte(strings.Repeat("x", 32))}, map[string]any{"sub": "u1"}),
		"nothing":        "",
	} {
		if _, err := k.Check(ctx, "Bearer "+raw); err == nil {
			t.Errorf("%s: let in", what)
		}
	}
	if _, err := k.Check(ctx, s.token(t, map[string]any{"sub": "u1"})); err == nil {
		t.Error("without Bearer: let in")
	}
	// A new key is found, an unknown one does not cause a request every time.
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	s.key, s.id, k.tried = key, "k2", time.Time{}
	if _, err := k.Check(ctx, "Bearer "+s.token(t, map[string]any{"sub": "u1"})); err != nil {
		t.Fatal("after a change of the keys: ", err)
	}
	// The sign-in service is away: for a while the known keys do, then nobody gets in.
	s.down, k.tried, k.read = true, time.Time{}, time.Now().Add(-30*time.Minute)
	if _, err := k.Check(ctx, "Bearer "+s.token(t, map[string]any{"sub": "u1"})); err != nil {
		t.Fatal(err)
	}
	k.tried, k.read = time.Time{}, time.Now().Add(-2*time.Hour)
	if _, err := k.Check(ctx, "Bearer "+s.token(t, map[string]any{"sub": "u1"})); err == nil {
		t.Fatal("let in with old keys")
	}
}

type world struct {
	t       *testing.T
	s       *Service
	at      string
	signer  *signer
	x       *Collection
	d       connect.Destination
	visible func()
	mu      sync.Mutex
	log     []Entry
	noLog   bool
}

const file = "file"

var pages, rights, who = storetest.Items("Pages"), storetest.Access(), &connect.Target{Schema: storetest.Schema, Name: "principals", Keys: []string{"principal_id"},
	Columns: []connect.Column{{Name: "principal_id", Type: connect.String}, {Name: "kind", Type: connect.String}, {Name: "name", Type: connect.String},
		{Name: "email", Type: connect.String}, {Name: "matches", Type: connect.List}, {Name: "state", Type: connect.String}}}

func (w *world) write(t *connect.Target, rows ...connect.Row) {
	w.t.Helper()
	if err := w.d.Prepare(context.Background(), t); err != nil {
		w.t.Fatal(err)
	}
	if err := w.d.Apply(context.Background(), t, rows); err != nil {
		w.t.Fatal(err)
	}
	w.visible()
}

func (w *world) rules(list ...contract.Policy) {
	w.s.Engine.Load(contract.Bundle{Policies: list, Users: []contract.User{{ID: "u1", Username: "ann", Email: "ann@example.com"}, {ID: "u2", Username: "bob", Email: "bob@example.com"}},
		Agents: []contract.Agent{{ID: "a1", Subject: "bot", Owner: "u1"}},
		Tables: map[string]contract.TableInfo{}})
}

func (w *world) post(path string, header http.Header, in any) (int, map[string]any) {
	w.t.Helper()
	raw, _ := json.Marshal(in)
	r, _ := http.NewRequest(http.MethodPost, w.at+path, bytes.NewReader(raw))
	r.Header = header
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	out := map[string]any{}
	if json.Unmarshal(body, &out) != nil {
		w.t.Fatalf("%s: %d %s", path, res.StatusCode, body)
	}
	return res.StatusCode, out
}

func (w *world) as(claims map[string]any) http.Header {
	return http.Header{"Authorization": {"Bearer " + w.signer.token(w.t, claims)}}
}

func ann() map[string]any {
	return map[string]any{"sub": "u1", "email": "Ann@example.com", "email_verified": true}
}

// sees returns the first words of what is shown.
func (w *world) sees(claims map[string]any, more map[string]any) (int, string, map[string]any) {
	w.t.Helper()
	in := map[string]any{"collection": file, "question": "everything"}
	maps.Copy(in, more)
	code, out := w.post("/v1/search", w.as(claims), in)
	var got []string
	hits, _ := out["hits"].([]any)
	for _, h := range hits {
		first, _, _ := strings.Cut(h.(map[string]any)["text"].(string), " ")
		got = append(got, first)
	}
	slices.Sort(got)
	return code, strings.Join(got, " "), out
}

func (w *world) want(what string, claims, more map[string]any, code int, want string) map[string]any {
	w.t.Helper()
	gotCode, got, out := w.sees(claims, more)
	if gotCode != code || got != want {
		w.t.Fatalf("%s: got %d %q, want %d %q: %v", what, gotCode, got, code, want, out)
	}
	return out
}

func newWorld(t *testing.T, kind string, own connect.Settings, visible func()) *world {
	w := &world{t: t, signer: newSigner(t), visible: visible}
	back := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/search/queries" || r.Header.Get("X-Worker-Token") != "worker" {
			t.Errorf("a request to %s", r.URL.Path)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.noLog {
			rw.WriteHeader(http.StatusBadGateway)
			return
		}
		var in struct {
			Queries []Entry `json:"queries"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		w.log = append(w.log, in.Queries...)
		rw.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(back.Close)
	client := cp.New(back.URL, "worker")
	e := policy.NewEngine(time.Hour)
	access.Register(e)
	residency.Register(e)
	own["rights"], own["filter_columns"] = "access", "owner"
	settings := storetest.Settings(storetest.NewEmbeds(t), own)
	w.x = &Collection{ID: "c1", Name: file, Store: kind, Destination: "d1", Settings: settings, Schema: storetest.Schema, Table: "Pages", PerMinute: 1000}
	w.s = New(e, &Catalog{CP: client}, &Journal{CP: client})
	w.s.Catalog.Set([]*Collection{w.x})
	front := httptest.NewServer(w.s.Handler(&Tokens{Issuer: w.signer.URL, Audience: "search"}, "worker"))
	t.Cleanup(front.Close)
	w.at = front.URL
	var err error
	if w.d, err = vectors.Open(context.Background(), kind, settings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.d.Close() })
	person := func(id, mail string, matches ...string) connect.Row {
		raw, _ := json.Marshal(matches)
		return connect.Row{Key: []any{id}, TS: storetest.At(1), Pos: storetest.Pos(1), Values: []any{id, "person", id, mail, json.RawMessage(raw), "known"}}
	}
	w.write(rights, storetest.Seen("Pages", "1", "anyone", "anyone", "known", 1), storetest.Seen("Pages", "2", "u/Ann", "anyone", "known", 1),
		storetest.Seen("Pages", "3", "u/Bob", "anyone", "known", 1))
	w.write(who, person("a", "ann@example.com", "u/Ann", "anyone"), person("b", "bob@example.com", "u/Bob", "anyone"))
	w.write(pages, storetest.Item("1", storetest.Paragraph("aaaa")+"Call 212-555-0143 or write to carl@example.com.", 1),
		storetest.Item("2", storetest.Paragraph("bbbb"), 1), storetest.Item("3", storetest.Paragraph("cccc"), 1))
	return w
}

func rule(module, effect string, change func(*contract.Policy)) contract.Policy {
	p := contract.Policy{ID: "p1", Version: 1, Module: module, Name: "rule", Mode: contract.ModeEnforce, Scope: contract.Scope{Subjects: []string{"*"}, Tables: []string{"*"}}, Rule: contract.Rule{Effect: effect}}
	if change != nil {
		change(&p)
	}
	return p
}

func TestSearchWithFake(t *testing.T) {
	f := fake.New()
	server := httptest.NewServer(f)
	defer server.Close()
	scenario(t, newWorld(t, "opensearch", connect.Settings{"url": server.URL, "auth": "none"}, f.Refresh))
	if p := f.Problems(); p != "" {
		t.Fatal(p)
	}
}

func TestSearchWithQdrant(t *testing.T) {
	at := os.Getenv("QDRANT_TEST")
	if at == "" {
		t.Skip("QDRANT_TEST is not set")
	}
	own := connect.Settings{"url": at, "copy": "s" + strings.ToLower(rand.Text()[:8])}
	w := newWorld(t, "qdrant", own, func() {})
	scenario(t, w)
	last := maps.Clone(w.x.Settings)
	last["copy"] = "other"
	if err := vectors.RemoveCopy(context.Background(), "qdrant", last, own.Str("copy"), "", [][2]string{{w.x.Schema, w.x.Table}}); err != nil {
		t.Fatal(err)
	}
}

func scenario(t *testing.T, w *world) {
	w.want("no rules yet", ann(), nil, 503, "")
	w.rules()
	out := w.want("ann", ann(), nil, 200, "Call aaaa bbbb")
	if raw, _ := json.Marshal(out); strings.Contains(string(raw), "held") {
		t.Fatal("the caller learns what was held back")
	}
	w.want("bob", map[string]any{"sub": "u2", "email": "bob@example.com", "email_verified": true}, nil, 200, "Call aaaa cccc")
	w.want("the address is not checked", map[string]any{"sub": "u1", "email": "ann@example.com"}, nil, 200, "")
	w.want("nobody we know", map[string]any{"sub": "u9", "email": "x@example.com", "email_verified": true}, nil, 403, "")
	w.want("an agent of ann", map[string]any{"sub": "u1", "email": "ann@example.com", "email_verified": true, "azp": "bot"}, nil, 200, "Call aaaa bbbb")
	w.want("an application that nobody registered", map[string]any{"sub": "u1", "email": "ann@example.com", "email_verified": true, "azp": "x"}, nil, 403, "")
	w.want("an agent on its own", map[string]any{"sub": "bot"}, nil, 200, "")
	for _, h := range []http.Header{{}, {"Authorization": {"Bearer x"}}, {"X-Worker-Token": {"worker"}}} {
		if code, _ := w.post("/v1/search", h, map[string]any{"collection": file, "question": "x"}); code != 401 {
			t.Fatal("without a token: ", code)
		}
	}

	// What a caller sends cannot widen the rights.
	for _, more := range []map[string]any{{"principals": []string{"u/Bob"}}, {"filter": map[string]any{"_cdc_readers": "u/Bob"}}, {"filter": map[string]any{"owner": map[string]any{"$ne": ""}}},
		{"filter": map[string]any{"body": "x"}}, {"question": ""}, {"question": strings.Repeat("x", 5000)}, {"limit": 1000}, {"limit": -1}} {
		w.want("a wrong request", ann(), more, 400, "")
	}
	w.want("another collection", ann(), map[string]any{"collection": "x"}, 404, "")
	w.want("a condition", ann(), map[string]any{"filter": map[string]any{"owner": "ann"}}, 200, "Call aaaa bbbb")
	w.want("a condition that fits nothing", ann(), map[string]any{"filter": map[string]any{"owner": "eve"}}, 200, "")

	// Rules of the platform.
	looked := map[string]contract.TableInfo{strings.ToLower(storetest.Schema + ".Pages"): {Tags: map[string][]string{"id": {}, "body": {}, "owner": {}}}}
	w.rules(rule(contract.ModuleAccess, "deny", nil))
	w.want("a rule that refuses", ann(), nil, 403, "")
	mask := func(column string) contract.Policy {
		return rule(contract.ModuleAccess, "mask", func(p *contract.Policy) { p.Rule.Columns, p.Rule.MaskType = []string{column}, "REDACT" })
	}
	w.rules(mask("body"))
	w.want("the text is hidden", ann(), nil, 403, "")
	w.rules(mask("owner"))
	w.want("a table that nobody looked at", ann(), nil, 403, "") // it could have the column under another name
	w.s.Engine.Load(contract.Bundle{Policies: []contract.Policy{mask("owner")}, Users: []contract.User{{ID: "u1", Username: "ann"}}, Tables: looked})
	out = w.want("a column is hidden", ann(), nil, 200, "Call aaaa bbbb")
	for _, h := range out["hits"].([]any) {
		if h.(map[string]any)["columns"].(map[string]any)["owner"] == "ann" {
			t.Fatal("a hidden column is shown")
		}
	}
	w.want("a condition on a hidden column", ann(), map[string]any{"filter": map[string]any{"owner": "ann"}}, 403, "")
	w.rules(rule(contract.ModuleAccess, "filter", func(p *contract.Policy) { p.Rule.RowFilter = "id = '1'" }))
	w.want("a rule about rows", ann(), nil, 403, "")
	w.rules(rule(contract.ModuleAccess, "mask", func(p *contract.Policy) { p.Rule.Tags, p.Rule.MaskType = []string{"personal"}, "REDACT" }))
	raw, _ := json.Marshal(w.want("personal values are hidden", ann(), nil, 403, "")) // nobody checked these columns, so all could hold one
	if !strings.Contains(string(raw), "body") {
		t.Fatalf("%s", raw)
	}
	checked := contract.Bundle{Policies: []contract.Policy{rule(contract.ModuleAccess, "mask", func(p *contract.Policy) { p.Rule.Tags, p.Rule.MaskType = []string{"personal"}, "REDACT" })},
		Users: []contract.User{{ID: "u1", Username: "ann"}}, Tables: looked}
	w.s.Engine.Load(checked)
	raw, _ = json.Marshal(w.want("personal values inside of texts are hidden", ann(), nil, 200, "Call aaaa bbbb"))
	if strings.Contains(string(raw), "carl@") || strings.Contains(string(raw), "212-555-0143") {
		t.Fatalf("%s", raw)
	}
	// Region rules know this service as the engine "search", which is what a person types under Residency.
	inEurope := contract.Bundle{Policies: []contract.Policy{rule(contract.ModuleResidency, "deny", func(p *contract.Policy) { p.Rule.AllowedRegions = []string{"eu-west-1"} })},
		Users: []contract.User{{ID: "u1", Username: "ann"}}, Tables: map[string]contract.TableInfo{strings.ToLower(storetest.Schema + ".Pages"): {Tags: map[string][]string{"id": {}, "body": {}, "owner": {"personal"}}}}}
	w.s.Engine.Load(inEurope)
	raw, _ = json.Marshal(w.want("the region of the search is not set", ann(), nil, 403, ""))
	if !strings.Contains(string(raw), "the engine search is not set") {
		t.Fatalf("%s", raw)
	}
	inEurope.Options = map[string]json.RawMessage{contract.ModuleResidency: json.RawMessage(`{"engines": [{"engine": "search", "region": "eu-west-1"}]}`)}
	w.s.Engine.Load(inEurope)
	w.want("the search runs in an allowed region", ann(), nil, 200, "Call aaaa bbbb")
	w.rules()

	// A right is taken away.
	w.write(rights, storetest.Seen("Pages", "2", "u/Bob", "anyone", "known", 5))
	w.want("after a right was taken away", ann(), nil, 200, "Call aaaa")

	// Agents.
	mcp := func(claims map[string]any, method string, params any) map[string]any {
		_, out := w.post("/mcp", w.as(claims), map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		return out
	}
	call := func(claims map[string]any, args map[string]any) string {
		raw, _ := json.Marshal(mcp(claims, "tools/call", map[string]any{"name": "search", "arguments": args}))
		return string(raw)
	}
	ask := map[string]any{"collection": file, "question": "everything"}
	if got := call(ann(), ask); !strings.Contains(got, "aaaa") || strings.Contains(got, "bbbb") || strings.Contains(got, "cccc") {
		t.Fatal(got)
	}
	if got := call(map[string]any{"sub": "u9"}, ask); !strings.Contains(got, "not known here") || strings.Contains(got, "aaaa") {
		t.Fatal(got)
	}
	if code, _ := w.post("/mcp", http.Header{}, map[string]any{}); code != 401 {
		t.Fatal(code)
	}
	list, _ := json.Marshal(mcp(ann(), "tools/call", map[string]any{"name": "list_collections", "arguments": map[string]any{}}))
	if !strings.Contains(string(list), `\"name\":\"file\"`) {
		t.Fatalf("%s", list)
	}

	// Trying as somebody.
	try := func(token string, more map[string]any) (int, map[string]any) {
		in := map[string]any{"collection": w.x, "question": "everything", "limit": 10}
		maps.Copy(in, more)
		return w.post("/internal/try", http.Header{"X-Worker-Token": {token}}, in)
	}
	code, tried := try("worker", map[string]any{"email": "bob@example.com"})
	if raw, _ := json.Marshal(tried); code != 200 || len(tried["documents"].([]any)) != 3 || strings.Contains(string(raw), "aaaa") {
		t.Fatalf("%d %s", code, raw)
	}
	if code, _ := try("x", nil); code != 401 {
		t.Fatal(code)
	}

	// The log.
	w.x.LogQuestions = true
	w.want("with the question", ann(), map[string]any{"question": "who is it"}, 200, "Call aaaa")
	w.s.Journal.flush(context.Background())
	last, count := w.log[len(w.log)-1], len(w.log)
	if last.Question != "who is it" || last.Who != "user:u1" || last.Hits != 2 || last.Outcome != "answered" || w.log[0].Question != "" || w.log[0].Held != 0 {
		t.Fatalf("%+v %+v", w.log[0], last)
	}
	w.noLog = true
	w.want("the log is away", ann(), nil, 200, "Call aaaa")
	w.s.Journal.flush(context.Background())
	w.noLog = false
	w.s.Journal.flush(context.Background())
	if len(w.log) != count+1 {
		t.Fatalf("%d lines, want %d", len(w.log), count+1)
	}
	w.s.Journal.list = make([]Entry, journalMost)
	w.want("the log is full", ann(), nil, 503, "")
	w.s.Journal.list = nil
	w.x.PerMinute = 1
	w.s.limits = limiter{}
	w.sees(ann(), nil)
	w.want("too often", ann(), nil, 429, "")
	w.x.PerMinute = 1000
	w.s.Catalog.heard = time.Now().Add(-time.Hour)
	w.want("an old list", ann(), nil, 503, "")
	w.s.Catalog.Set(nil)
	w.want("switched off", ann(), nil, 404, "")
}
