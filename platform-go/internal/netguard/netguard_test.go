package netguard

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"testing"
)

func TestTheOtherCopyIsTheSame(t *testing.T) {
	for _, dir := range []string{"../../../cdc-sink-go/netguard/", "../../platform-go/internal/netguard/"} {
		for _, name := range []string{"netguard.go", "netguard_test.go"} {
			theirs, err := os.ReadFile(dir + name)
			if err != nil {
				continue // the other module is not here
			}
			if ours, _ := os.ReadFile(name); !bytes.Equal(ours, theirs) {
				t.Errorf("%s differs from %s", name, dir)
			}
		}
	}
}

func clean(t *testing.T) {
	for _, name := range []string{"ALLOWED_INTERNAL_HOSTS", "INTERNAL_NETWORKS", "CATALOG_URI", "S3_ENDPOINT", "KUBERNETES_SERVICE_HOST"} {
		t.Setenv(name, "")
	}
}

func TestBlocked(t *testing.T) {
	clean(t)
	t.Setenv("INTERNAL_NETWORKS", "10.244.0.0/16")
	t.Setenv("REDIS_URL", "redis://:pw@10.9.0.7:6379/0")
	t.Setenv("ISSUER_URL", "https://203.0.114.9/login")
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "0.0.0.0": true, "::": true, "::ffff:127.0.0.1": true, "169.254.169.254": true, "fe80::1": true,
		"64:ff9b::a9fe:a9fe": true, "2002:7f00:1::": true, "168.63.129.16": true, "100.100.100.200": true, "fd00:ec2::254": true, "224.0.0.1": true,
		"10.244.3.4": true, "10.9.0.7": true, // networks and services of this installation
		"10.9.0.8": false, "192.168.1.5": false, "172.16.0.9": false, "fd12::1": false, "52.216.1.1": false, "2600:1f18::1": false,
		"203.0.114.9": false, // a public service that others use too
	} {
		if got := blocked(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: blocked %v, want %v", ip, got, want)
		}
	}
}

func TestKubernetes(t *testing.T) {
	clean(t)
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
	t.Setenv("CATALOG_URI", "http://fusion-nessie:19120/iceberg/")
	for _, host := range []string{"fusion-redis", "redis.prod.svc", "redis.prod.svc.cluster.local", "10.110.4.5"} {
		if _, err := Resolve(context.Background(), host, "6379"); !errors.Is(err, ErrInternal) {
			t.Errorf("%s: %v", host, err)
		}
	}
	if !allowed("fusion-nessie", "19120") || allowed("fusion-nessie", "9000") {
		t.Error("only the catalog itself is open")
	}
}

func TestAllowed(t *testing.T) {
	clean(t)
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "lake.corp, 127.0.0.1:9000,[::1]:81")
	t.Setenv("S3_ENDPOINT", "http://minio:9000")
	for at, want := range map[[2]string]bool{{"lake.corp", "1"}: true, {"LAKE.corp", "2"}: true, {"evil-lake.corp", "1"}: false,
		{"127.0.0.1", "9000"}: true, {"127.0.0.1", "9001"}: false, {"::1", "81"}: true, {"minio", "9000"}: true, {"bucket.minio", "9000"}: true,
		{"minio", "9001"}: false, {"", "80"}: false} {
		if got := allowed(at[0], at[1]); got != want {
			t.Errorf("%v: %v", at, got)
		}
	}
}

func TestCheckURL(t *testing.T) {
	clean(t)
	for raw, want := range map[string]error{"https://lake.example.com/iceberg": nil, "http://10.0.0.5:19120": nil, "http://127.0.0.1/x": ErrInternal,
		"http://[::1]:80/": ErrInternal, "http://169.254.169.254/latest": ErrInternal, "https://h/x?": errForm, "https://h/x#a": errForm,
		"file:///etc/passwd": errForm, "gopher://h": errForm, "": errForm} {
		if _, err := CheckURL(raw); !errors.Is(err, want) {
			t.Errorf("%q: %v, want %v", raw, err, want)
		}
	}
}

// A name that passes a check of its text still ends at the check of the address, and so does a redirect.
func TestConnections(t *testing.T) {
	clean(t)
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer srv.Close()
	at, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: Transport(), CheckRedirect: NoRedirects}
	if _, err := client.Get("http://localhost:" + at.Port()); !errors.Is(err, ErrInternal) || asked != 0 {
		t.Fatalf("%v, asked %d times", err, asked)
	}
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "localhost:"+at.Port())
	res, err := client.Get("http://localhost:" + at.Port())
	if err != nil || res.StatusCode != http.StatusFound || asked != 1 {
		t.Fatalf("%v, asked %d times", err, asked)
	}
	_ = res.Body.Close()
	if _, err := Dial(context.Background(), "unix", "/var/run/docker.sock"); !errors.Is(err, ErrInternal) {
		t.Fatal(err)
	}
}

func TestSame(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"http://nessie:19120/api/v2", "http://Nessie:19120/iceberg/", true}, {"https://h", "https://h:443/x", true},
		{"http://nessie:19120", "http://nessie:19121", false}, {"http://nessie.evil.com:19120", "http://nessie:19120", false}, {"", "", false}} {
		if got := Same(c.a, c.b); got != c.want {
			t.Errorf("%s and %s: %v", c.a, c.b, got)
		}
	}
}
