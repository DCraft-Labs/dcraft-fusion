package netsuite

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

// fake follows NetSuite's documentation: the token endpoint for client credentials with a PS256
// assertion, SuiteQL with "Prefer: transient", at most 1000 rows, "links" in every row and 429
// CONCURRENCY_LIMIT_EXCEEDED.
type fake struct {
	t    *testing.T
	key  *rsa.PublicKey
	mu   sync.Mutex
	rows map[int]string // id to name
	at   map[int]string // id to the date of its last change
	busy int
	url  string
}

func (f *fake) set(id int, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[id], f.at[id] = name, time.Now().UTC().Format(layout)
}

var (
	afterID = regexp.MustCompile(`t\.id > (-?\d+) ORDER BY t\.id$`)
	sinceAt = regexp.MustCompile(`TO_DATE\('([0-9: -]+)'`)
)

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		apptest.JSON(w, M{"status": status, "o:errorDetails": []M{{"o:errorCode": code}}})
	}
	if r.URL.Path == "/services/rest/auth/oauth2/v1/token" {
		parts := strings.Split(r.FormValue("client_assertion"), ".")
		if len(parts) != 3 || r.FormValue("grant_type") != "client_credentials" {
			fail(400, "invalid_request")
			return
		}
		var head, claims M
		for i, into := range []*M{&head, &claims} {
			raw, _ := base64.RawURLEncoding.DecodeString(parts[i])
			_ = json.Unmarshal(raw, into)
		}
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		if rsa.VerifyPSS(f.key, crypto.SHA256, sum[:], sig, nil) != nil || head["alg"] != "PS256" || head["kid"] != "cert1" ||
			claims["iss"] != "client1" || claims["aud"] != f.url+r.URL.Path || claims["exp"].(float64)-claims["iat"].(float64) >= 3600 {
			fail(400, "invalid_grant")
			return
		}
		apptest.JSON(w, M{"access_token": "at-1", "expires_in": "3600", "token_type": "bearer"})
		return
	}
	if r.Header.Get("Authorization") != "Bearer at-1" {
		fail(401, "INVALID_LOGIN")
		return
	}
	var ask struct{ Q string }
	if r.URL.Path != "/services/rest/query/v1/suiteql" || r.Header.Get("Prefer") != "transient" || r.URL.Query().Get("limit") != "1000" ||
		json.NewDecoder(r.Body).Decode(&ask) != nil {
		fail(400, "INVALID_PARAMETER")
		return
	}
	if f.busy > 0 {
		f.busy--
		fail(429, "CONCURRENCY_LIMIT_EXCEEDED")
		return
	}
	if strings.Contains(ask.Q, "MAX(") {
		newest := ""
		for _, at := range f.at {
			newest = max(newest, at)
		}
		apptest.JSON(w, M{"items": []M{{"links": []any{}, "newest": newest}}, "hasMore": false})
		return
	}
	m := afterID.FindStringSubmatch(ask.Q)
	if m == nil || !strings.Contains(ask.Q, "FROM customer t") {
		fail(400, "INVALID_QUERY")
		return
	}
	after, _ := strconv.Atoi(m[1])
	since := ""
	if s := sinceAt.FindStringSubmatch(ask.Q); s != nil {
		since = s[1]
	}
	var ids []int
	for id := range f.rows {
		if id > after && f.at[id] >= since {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	items := []M{}
	for _, id := range ids[:min(1000, len(ids))] {
		row := M{"links": []any{}, "id": strconv.Itoa(id)}
		if !strings.HasPrefix(ask.Q, "SELECT t.id FROM") {
			row["companyname"] = f.rows[id]
			row[changedAs] = f.at[id]
		}
		items = append(items, row)
	}
	apptest.JSON(w, M{"items": items, "hasMore": len(ids) > 1000, "count": len(items)})
}

func start(t *testing.T, f *fake, key *rsa.PrivateKey) *source {
	apptest.Local(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	old := hostOf
	hostOf = func(a string) string {
		if a != "123-sb1" {
			t.Errorf("host of %s", a)
		}
		return srv.URL
	}
	t.Cleanup(func() { hostOf = old })
	text := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: must(x509.MarshalPKCS8PrivateKey(key))}))
	opened, err := open(context.Background(), connect.Settings{"account": "123_SB1", "client_id": "client1", "certificate_id": "cert1",
		"private_key": text, "records": "customer"})
	if err != nil {
		t.Fatal(err)
	}
	g := opened.(*source)
	sign := g.c.Sign
	g.c = appkit.NewClient("NetSuite", 100_000)
	g.c.Sign = sign
	g.m.Poll, g.m.Compare = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { g.Close() })
	return g
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestLoadChangesAndDeletes(t *testing.T) {
	key := must(rsa.GenerateKey(rand.Reader, 2048))
	f := &fake{t: t, key: &key.PublicKey, rows: map[int]string{}, at: map[int]string{}, busy: 1}
	for id := 1; id <= 2300; id++ {
		f.set(id, "a")
	}
	g := start(t, f, key)
	feed := apptest.New(t, schema, "customer")
	stop := feed.Start(func(ctx context.Context) error { return g.m.Read(ctx, feed) })
	defer stop()
	feed.Until(func() bool { return feed.Len("customer") == 2300 })
	if row := feed.Row("customer", "1"); row["companyname"] != "a" || row[changedAs] != nil || row["links"] != nil {
		t.Fatalf("%v", row)
	}
	f.set(5, "changed")
	f.set(2301, "new")
	feed.Until(func() bool {
		return feed.Row("customer", "5")["companyname"] == "changed" && feed.Len("customer") == 2301
	})
	f.mu.Lock()
	delete(f.rows, 1500)
	f.mu.Unlock()
	feed.Until(func() bool { return feed.Row("customer", "1500") == nil })
}

func TestWrongKeyIsRefused(t *testing.T) {
	key, other := must(rsa.GenerateKey(rand.Reader, 2048)), must(rsa.GenerateKey(rand.Reader, 2048))
	g := start(t, &fake{t: t, key: &key.PublicKey, rows: map[int]string{}, at: map[int]string{}}, other)
	err := g.Check(context.Background())
	if err == nil || strings.Contains(err.Error(), "PRIVATE") || !appkit.Lasting(err) {
		t.Fatalf("got %v", err)
	}
}
