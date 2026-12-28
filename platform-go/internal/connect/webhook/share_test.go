package webhook

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit/apptest"
	"dcraft/platform/internal/connect/share"
)

const testSecret = "a-secret-of-good-length"

func send(t *testing.T, server, path, body string) int {
	t.Helper()
	r, _ := http.NewRequest("POST", server+"/hooks/"+path, strings.NewReader(body))
	r.Header.Set("X-Sig", hex.EncodeToString(mac([]byte(testSecret), body)))
	client := &http.Client{Timeout: 20 * time.Second}
	res, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// serve reads one webhook source until the test ends.
func serve(t *testing.T, given connect.Settings) *apptest.Feed {
	t.Helper()
	set := connect.Settings{"scheme": "generic", "signature_header": "X-Sig", "secret": testSecret}
	for k, v := range given {
		set[k] = v
	}
	s, err := newSource(set)
	if err != nil {
		t.Fatal(err)
	}
	f := apptest.New(t, schema, table)
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- s.read(ctx, f) }()
	t.Cleanup(func() { stop(); <-ended })
	select {
	case err := <-ended:
		ended <- err
		t.Fatalf("the source %v does not read: %v", given["address"], err)
	case <-time.After(150 * time.Millisecond):
	}
	return f
}

func TestAnAddressBelongsToOneSource(t *testing.T) {
	t.Setenv("CONNECT_WEBHOOK_LISTEN", "127.0.0.1:0")
	server := httptest.NewServer(handler())
	defer server.Close()
	// Another customer chose the same name and started first.
	other := serve(t, connect.Settings{"endpoint": "orders", "address": "bbbb", "customer": "b"})
	mine := serve(t, connect.Settings{"endpoint": "orders", "address": "aaaa", "customer": "a", "short_address": true})
	for i, path := range []string{"aaaa/orders", "orders"} { // the second one is an address from before
		if got := send(t, server.URL, path, fmt.Sprint(i)); got != 200 || mine.Len(table) != i+1 || other.Len(table) != 0 {
			t.Errorf("%s: answer %d, %d rows for the owner, %d for the other", path, got, mine.Len(table), other.Len(table))
		}
	}
	if got := send(t, server.URL, "bbbb/orders", "x"); got != 200 || other.Len(table) != 1 {
		t.Errorf("the address of the other source: %d", got)
	}
	for _, path := range []string{"bbbb/other", "cccc/orders"} {
		if got := send(t, server.URL, path, "x"); got != 503 {
			t.Errorf("%s: %d", path, got)
		}
	}
}

func TestSlowSendersDoNotBlockOthers(t *testing.T) {
	t.Setenv("CONNECT_WEBHOOK_LISTEN", "127.0.0.1:0")
	server := httptest.NewServer(handler())
	defer server.Close()
	serve(t, connect.Settings{"endpoint": "slow", "address": "aaaa", "customer": "a", "short_address": true})
	serve(t, connect.Settings{"endpoint": "fast", "address": "bbbb", "customer": "b", "short_address": true})
	for range 100 { // no login is needed for this
		c, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		fmt.Fprintf(c, "POST /hooks/slow HTTP/1.1\r\nHost: x\r\nContent-Length: 900000\r\n\r\nx")
	}
	time.Sleep(300 * time.Millisecond)
	for _, name := range []string{"fast", "slow"} {
		if got := send(t, server.URL, name, "x"); got != 200 {
			t.Errorf("%s is blocked: %d", name, got)
		}
	}
}

// A preview reads the source as a connection does. An event that it confirms would be lost.
func TestAPreviewReceivesNothing(t *testing.T) {
	t.Setenv("CONNECT_WEBHOOK_LISTEN", "127.0.0.1:0")
	s, err := newSource(connect.Settings{"endpoint": "looked-at", "scheme": "generic", "signature_header": "X-Sig", "secret": testSecret})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer stop()
	if err := s.read(ctx, apptest.New(t, schema, table)); err == nil || ctx.Err() != nil {
		t.Errorf("the preview waits for events: %v", err)
	}
}

func TestTheMemoryIsShared(t *testing.T) {
	t.Setenv("CONNECT_WEBHOOK_LISTEN", "127.0.0.1:0")
	server := httptest.NewServer(handler())
	defer server.Close()
	was := inMemory
	defer func() { inMemory = was }()
	inMemory = &share.Share{All: 5 * oneShare, Each: 3 * oneShare}
	serve(t, connect.Settings{"endpoint": "one", "address": "aaaa", "customer": "a"})
	serve(t, connect.Settings{"endpoint": "two", "address": "bbbb", "customer": "a"})
	serve(t, connect.Settings{"endpoint": "one", "address": "cccc", "customer": "c"})
	large := strings.Repeat("x", 4*oneShare)
	if got := send(t, server.URL, "aaaa/one", large); got != 503 {
		t.Errorf("more than the share of a customer: %d", got)
	}
	inMemory.Take("a", 3*oneShare) // what the customer's own events hold
	for path, want := range map[string]int{"aaaa/one": 503, "bbbb/two": 503, "cccc/one": 200} {
		if got := send(t, server.URL, path, "x"); got != want {
			t.Errorf("%s: %d instead of %d", path, got, want)
		}
	}
	inMemory.Give("a", 3*oneShare)
	got := send(t, server.URL, "bbbb/two", "x")
	bytes, by := inMemory.Used()
	if requests, _ := arriving.Used(); got != 200 || bytes != 0 || by != 0 || requests != 0 {
		t.Errorf("answer %d; %d bytes and %d requests were not given back", got, bytes, requests)
	}
}
