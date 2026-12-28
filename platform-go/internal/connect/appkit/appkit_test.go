package appkit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestInternalAddressesAreRefused(t *testing.T) {
	t.Setenv("CONNECT_ALLOWED_INTERNAL_HOSTS", "")
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "::1", "fe80::1",
		"fd00:ec2::254", "::ffff:10.0.0.1", "::ffff:169.254.169.254", "64:ff9b::a9fe:a9fe", "224.0.0.1", "255.255.255.255", "::", "192.0.0.192"} {
		if Public(netip.MustParseAddr(a)) {
			t.Errorf("%s passes as public", a)
		}
	}
	for _, a := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		if !Public(netip.MustParseAddr(a)) {
			t.Errorf("%s is refused", a)
		}
	}
	for _, u := range []string{"http://example.com", "https://169.254.169.254/latest", "https://[::1]/", "https://a:b@example.com", "file:///etc/passwd", ""} {
		if _, err := CheckURL(u); err == nil {
			t.Errorf("%s was accepted", u)
		}
	}
	hit := atomic.Bool{}
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	defer s.Close()
	// localhost is an ordinary name whose address turns out to be internal: what a changed DNS
	// entry looks like to the client.
	at := strings.Replace(s.URL, "127.0.0.1", "localhost", 1)
	if err := NewClient("X", 100).Get(context.Background(), at, nil); !errors.Is(err, ErrInternal) || hit.Load() {
		t.Fatalf("a name with an internal address: %v, reached %v", err, hit.Load())
	}
}

func TestRedirectsDoNotCarryTheLoginAway(t *testing.T) {
	t.Setenv("CONNECT_ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	hit := atomic.Bool{}
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	}))
	defer s.Close()
	c := NewClient("X", 100)
	c.Sign = func(_ context.Context, r *http.Request) error { r.Header.Set("X-Key", "secret"); return nil }
	if err := c.Get(context.Background(), s.URL, nil); err == nil || hit.Load() {
		t.Fatalf("the redirect was followed: %v", err)
	}
}

func TestWaitsAsLongAsTold(t *testing.T) {
	t.Setenv("CONNECT_ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	n, first := atomic.Int32{}, time.Time{}
	var gap time.Duration
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) == 1 {
			first = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		gap = time.Since(first)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer s.Close()
	if err := NewClient("X", 100).Get(context.Background(), s.URL, nil); err != nil || gap < 950*time.Millisecond {
		t.Fatalf("err %v, waited %v", err, gap)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if d, ok := retryAfter(http.Header{"Retry-After": {"Thu, 01 Jan 2026 00:01:00 GMT"}}, now); !ok || d != time.Minute {
		t.Fatalf("a date was read as %v", d)
	}
}

func TestErrorsHoldNoSecrets(t *testing.T) {
	t.Setenv("CONNECT_ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"hunter2 is wrong"}`))
	}))
	c := NewClient("X", 100)
	_, err := Grant(context.Background(), c, s.URL+"/token?key=hunter2", url.Values{"client_secret": {"hunter2"}}, "", "")
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "invalid_client") {
		t.Fatalf("error: %v", err)
	}
	s.Close()
	_, _, err = c.Do(context.Background(), Req{Method: "GET", URL: s.URL + "/?key=hunter2", Tries: 1})
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("error: %v", err)
	}
}

func TestGroupsInCircles(t *testing.T) {
	var g Groups
	g.Person("ann", "a")
	g.Nested("a", "b")
	g.Nested("b", "c")
	g.Nested("c", "a")
	if got := strings.Join(g.Of("ann"), ""); got != "abc" {
		t.Fatal(got)
	}
	if len(g.Of("bob")) != 0 {
		t.Fatal("a stranger is in a group")
	}
}

func TestSetsSurviveStorage(t *testing.T) {
	var s KeySet
	_ = s.Set("k", "note")
	raw, _ := s.MarshalJSON()
	var back KeySet
	if err := back.UnmarshalJSON(raw); err != nil || back.Get("k") != "note" || back.Len() != 1 {
		t.Fatal(err, back)
	}
	var i, j IDSet
	i.Add(1 << 40)
	i.Add(7)
	raw, _ = i.MarshalJSON()
	if err := j.UnmarshalJSON(raw); err != nil || !j.Has(1<<40) || j.Len() != 2 {
		t.Fatal(err)
	}
}
