package connect

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"dcraft/platform/internal/netguard"
)

// quiet listens on this computer and reports every connection.
func quiet(t *testing.T) (port int, calls func() int) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	came := make(chan bool, 100)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
			came <- true
		}
	}()
	return l.Addr().(*net.TCPAddr).Port, func() int { time.Sleep(50 * time.Millisecond); return len(came) }
}

func TestAddressesOfThisInstallation(t *testing.T) {
	port, calls := quiet(t)
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "")
	for _, host := range []string{"127.0.0.1", "localhost", "::1", "::ffff:127.0.0.1", "169.254.169.254", "fe80::1", "168.63.129.16", "0.0.0.0"} {
		at := net.JoinHostPort(host, strconv.Itoa(port))
		if err := Reachable(t.Context(), host, port); !isFatal(err) {
			t.Errorf("%s: %v", host, err)
		}
		for _, network := range []string{"tcp", "udp"} {
			if _, err := Dial(t.Context(), network, at); !isFatal(err) || !errors.Is(err, netguard.ErrInternal) {
				t.Errorf("%s %s: %v", network, host, err)
			}
		}
	}
	if _, err := Dial(t.Context(), "unix", "/tmp/.s.PGSQL.5432"); !isFatal(err) {
		t.Error("a socket file", err)
	}
	if calls() != 0 {
		t.Fatal("something was called")
	}
	for _, host := range []string{"10.1.2.3", "192.168.7.7", "172.20.1.1", "203.0.113.5", "fd12::7"} { // databases on the premises
		if err := Reachable(t.Context(), host, 5432); err != nil {
			t.Errorf("%s: %v", host, err)
		}
	}
	if err := Reachable(t.Context(), "nobody.invalid", 5432); err != nil {
		t.Error("a name that is not there yet is no reason to stop", err)
	}
	if _, err := Dial(t.Context(), "tcp", "nobody.invalid:5432"); isFatal(err) || err == nil {
		t.Error(err)
	}
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "localhost:"+strconv.Itoa(port))
	if conn, err := Dial(t.Context(), "tcp", "localhost:"+strconv.Itoa(port)); err != nil { // also ::1, where nobody answers
		t.Error(err)
	} else if conn.Close(); calls() != 1 {
		t.Error("the operator allowed it")
	}
	if Reachable(t.Context(), "localhost", port+1) == nil {
		t.Error("only this port was allowed")
	}
}

func TestHTTPOfThisInstallation(t *testing.T) {
	called := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer s.Close()
	client, _ := HTTP(time.Second)
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "")
	if _, err := client.Get(s.URL); !isFatal(err) || called != 0 {
		t.Fatal(err, called)
	}
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	if res, err := client.Get(s.URL); err != nil || res.StatusCode != http.StatusFound || called != 1 {
		t.Fatal("a redirect is not followed", err, called)
	}
}
