package webhook

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit/apptest"
)

// The examples come from the documentation of the senders.
func TestSignatures(t *testing.T) {
	body := "Hello, World!"
	h := http.Header{"X-Hub-Signature-256": {"sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"}}
	if _, ok := check(github, "", []byte("It's a Secret to Everybody"), h, body, time.Now()); !ok {
		t.Error("the example of GitHub is refused")
	}
	if _, ok := check(github, "", []byte("It's a Secret to Everybody"), h, body+" ", time.Now()); ok {
		t.Error("a changed body is accepted")
	}
	secret, now := []byte("0123456789abcdef"), time.Now()
	at, old := strconv.FormatInt(now.Unix(), 10), strconv.FormatInt(now.Add(-6*time.Minute).Unix(), 10)
	for _, c := range []struct {
		scheme, at string
		want       bool
	}{{standard, at, true}, {standard, old, false}, {stripe, at, true}, {stripe, old, false}, {slack, at, true}, {slack, old, false}, {shopify, at, true}, {generic, at, true}} {
		h := http.Header{}
		switch c.scheme {
		case standard:
			h.Set("webhook-id", "m1")
			h.Set("webhook-timestamp", c.at)
			h.Set("webhook-signature", "v1,AAAA v1,"+base64.StdEncoding.EncodeToString(mac(secret, "m1.", c.at, ".", body)))
		case stripe:
			h.Set("Stripe-Signature", "t="+c.at+",v1=00,v1="+hex.EncodeToString(mac(secret, c.at, ".", body))+",v0=1")
		case slack:
			h.Set("X-Slack-Request-Timestamp", c.at)
			h.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac(secret, "v0:", c.at, ":", body)))
		case shopify:
			h.Set("X-Shopify-Hmac-Sha256", base64.StdEncoding.EncodeToString(mac(secret, body)))
		case generic:
			h.Set("X-Sig", hex.EncodeToString(mac(secret, body)))
		}
		if _, ok := check(c.scheme, "X-Sig", secret, h, body, now); ok != c.want {
			t.Errorf("%s with time %s: %v", c.scheme, c.at, ok)
		}
		if _, ok := check(c.scheme, "X-Sig", []byte("another-secret-0"), h, body, now); ok {
			t.Errorf("%s accepts another secret", c.scheme)
		}
		if _, ok := check(c.scheme, "X-Sig", secret, http.Header{}, body, now); ok {
			t.Errorf("%s accepts a request without a signature", c.scheme)
		}
	}
}

// failing refuses rows, like Redis when it is away.
type failing struct{ *apptest.Feed }

func (failing) Rows(context.Context, string, string, []connect.Change) error {
	return errors.New("away")
}

func TestAnswersOnlyAfterStoring(t *testing.T) {
	t.Setenv("CONNECT_WEBHOOK_LISTEN", "127.0.0.1:0")
	server := httptest.NewServer(handler())
	defer server.Close()
	secret := "a-secret-of-good-length"
	open := func() *source {
		s, err := newSource(connect.Settings{"endpoint": "orders", "scheme": "generic", "signature_header": "X-Sig", "secret": secret, "max_kb": float64(1), "address": "own", "short_address": true})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	post := func(name, body, key string) int {
		r, _ := http.NewRequest("POST", server.URL+"/hooks/"+name, strings.NewReader(body))
		r.Header.Set("X-Sig", hex.EncodeToString(mac([]byte(key), body)))
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	ready := func() bool { return hooks.get("orders") != nil }
	f := apptest.New(t, schema, table)
	f.Run(func(ctx context.Context) error { return open().read(ctx, f) }, func() bool {
		if !ready() {
			return false
		}
		if got := post("orders", `{"type":"paid","n":1}`, secret); got != 200 || f.Len(table) != 1 {
			t.Errorf("answer %d with %d rows stored", got, f.Len(table))
		}
		if got := post("orders", `{"type":"paid","n":1}`, secret); got != 200 || f.Len(table) != 1 {
			t.Errorf("a replay: answer %d, %d rows", got, f.Len(table))
		}
		a, b := post("orders", "x", "wrong-secret-0000"), post("nobody", "x", secret)
		if a != 401 || b != 503 {
			t.Errorf("wrong signature %d, unknown name %d", a, b)
		}
		if got := post("orders", strings.Repeat("x", 2000), secret); got != 413 {
			t.Errorf("too large: %d", got)
		}
		if err := open().read(context.Background(), apptest.New(t, schema, table)); err == nil {
			t.Error("two sources share an endpoint")
		}
		return true
	})
	if got := post("orders", "later", secret); got != 503 {
		t.Errorf("after the end: %d", got)
	}
	for n := range 2 { // the second time in a row a person has to know
		done := make(chan error, 1)
		go func() { done <- open().read(context.Background(), failing{apptest.New(t, schema, table)}) }()
		for !ready() {
			time.Sleep(time.Millisecond)
		}
		if got := post("orders", "lost?", secret); got != 503 {
			t.Errorf("an event that was not stored was answered with %d", got)
		}
		if err := <-done; err == nil || connect.IsFatal(err) != (n == 1) {
			t.Errorf("failure %d was hidden or told too early: %v", n, err)
		}
	}
	for _, k := range []string{"no_such_column", "event_type"} {
		if err := usable([]connect.Wanted{{Schema: schema, Name: table, Keys: []string{k}}}); !connect.IsFatal(err) {
			t.Errorf("the key %s was accepted: %v", k, err)
		}
	}
	if err := usable([]connect.Wanted{{Keys: []string{"event_id"}}}); err != nil {
		t.Error(err)
	}
}

func TestAListBecomesARowForEachEntry(t *testing.T) {
	now, many := time.Now(), "["+strings.Repeat("1,", mostEntries)+"1]"
	for _, c := range []struct {
		body  string
		split bool
		want  []string // the bodies of the rows
	}{
		{`[{"type":"a","n":1},{"type":"b","n":2}]`, true, []string{`{"type":"a","n":1}`, `{"type":"b","n":2}`}},
		{` [ 1 , "x,y" ] `, true, []string{`1`, `"x,y"`}},
		{`[{"n":1},{"n":2}]`, false, []string{`[{"n":1},{"n":2}]`}},
		{`{"n":[1,2]}`, true, []string{`{"n":[1,2]}`}},
		{`[]`, true, []string{`[]`}},
		{`[1,2`, true, []string{`[1,2`}},
		{`[1,2] 3`, true, []string{`[1,2] 3`}},
		{many, true, []string{many}},
	} {
		e, in := &endpoint{scheme: generic, split: c.split}, &held{who: "a"}
		rows, err := e.rows(in, "m1", c.body, http.Header{}, now)
		if err != nil || len(rows) != len(c.want) {
			t.Fatalf("%.40s: %d rows, %v", c.body, len(rows), err)
		}
		for i, row := range rows {
			id := "m1"
			if len(rows) > 1 {
				id += "#" + strconv.Itoa(i+1)
			}
			if row["body"] != c.want[i] || row["event_id"] != id {
				t.Errorf("%.40s: row %d is %.60v", c.body, i, row)
			}
		}
		in.free()
	}
	if used, _ := inMemory.Used(); used != 0 {
		t.Errorf("%d bytes were not given back", used)
	}
	e := &endpoint{scheme: generic, split: true}
	if first, _ := e.rows(&held{who: "b"}, "", `[{"type":"a"}]`, http.Header{}, now); first[0]["event_type"] != "a" || !regexp.MustCompile(`^[\w-]{16}#1$`).MatchString(first[0]["event_id"].(string)) {
		t.Errorf("an entry without a signed ID: %v", first[0])
	}
	inMemory.Take("full", inMemory.Each)
	defer inMemory.Give("full", inMemory.Each)
	if _, err := e.rows(&held{who: "full"}, "", `[1]`, http.Header{}, now); err != errFull {
		t.Errorf("a list without room: %v", err)
	}
}
