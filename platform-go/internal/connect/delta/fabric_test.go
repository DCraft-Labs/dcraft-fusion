package delta

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse/trial"
)

// lake is OneLake as Microsoft describes it: the workspace is the container, only tokens of Microsoft Entra ID sign
// in, and nothing can be written outside of Files and Tables of an item.
// https://learn.microsoft.com/fabric/onelake/onelake-access-api and onelake-api-parity
type lake struct {
	mu       sync.Mutex
	objects  map[string][]byte
	at       map[string]time.Time
	blocks   map[string][]byte // of large objects
	careless bool
	odd      []string // requests that the real one refuses
}

const token = "canary-token"

type listed struct {
	XMLName  xml.Name `xml:"EnumerationResults"`
	Blobs    []named  `xml:"Blobs>Blob"`
	Prefixes []named  `xml:"Blobs>BlobPrefix"`
}
type named struct {
	Name  string
	Props *props `xml:"Properties,omitempty"`
}
type props struct {
	Modified string `xml:"Last-Modified"`
	Etag     string
	Length   int `xml:"Content-Length"`
	BlobType string
}

func etag(body []byte) string { return fmt.Sprintf(`"0x%X"`, md5.Sum(body)) }

func (l *lake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	refuse := func(status int, code string) {
		w.Header().Set("x-ms-error-code", code)
		w.WriteHeader(status)
	}
	if r.Header.Get("Authorization") != "Bearer "+token {
		refuse(401, "Unauthorized")
		return
	}
	key, ok := strings.CutPrefix(r.URL.Path, "/Sales Europe")
	if !ok {
		refuse(404, "ContainerNotFound")
		return
	}
	key = strings.TrimPrefix(key, "/")
	q := r.URL.Query()
	if q.Get("comp") == "list" {
		l.list(w, q.Get("prefix"), q.Get("delimiter"))
		return
	}
	comp := q.Get("comp")
	if !strings.HasPrefix(key, "dw.Lakehouse/Tables/") && !strings.HasPrefix(key, "dw.Lakehouse/Files/") || comp != "" && comp != "block" && comp != "blocklist" {
		l.odd = append(l.odd, r.Method+" "+key+" "+comp)
		refuse(400, "OperationNotSupported")
		return
	}
	body, there := l.objects[key]
	switch r.Method {
	case http.MethodPut:
		if there && r.Header.Get("If-None-Match") == "*" && !l.careless {
			refuse(409, "BlobAlreadyExists")
			return
		}
		body, _ = io.ReadAll(r.Body)
		if comp == "block" {
			l.blocks[key+q.Get("blockid")] = body
			w.WriteHeader(201)
			return
		} else if comp == "blocklist" {
			var list struct {
				Latest []string
			}
			if err := xml.Unmarshal(body, &list); err != nil {
				refuse(400, "InvalidBlockList")
				return
			}
			body = nil
			for _, id := range list.Latest {
				body = append(body, l.blocks[key+id]...)
			}
		}
		l.objects[key], l.at[key] = body, time.Now()
		w.Header().Set("Etag", etag(body))
		w.WriteHeader(201)
	case http.MethodDelete:
		if !there {
			refuse(404, "BlobNotFound")
			return
		}
		delete(l.objects, key)
		w.WriteHeader(202)
	default:
		if !there {
			refuse(404, "BlobNotFound")
			return
		}
		h, status, whole := w.Header(), 200, len(body)
		h.Set("Etag", etag(body))
		h.Set("Last-Modified", l.at[key].UTC().Format(http.TimeFormat))
		h.Set("x-ms-blob-type", "BlockBlob")
		sum := md5.Sum(body)
		h.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
		if want, ok := strings.CutPrefix(r.Header.Get("x-ms-range")+r.Header.Get("Range"), "bytes="); ok {
			from, to, _ := strings.Cut(want, "-")
			a, _ := strconv.Atoi(from)
			b := whole - 1
			if n, err := strconv.Atoi(to); err == nil {
				b = min(b, n)
			}
			if a > b {
				refuse(416, "InvalidRange")
				return
			}
			body, status = body[a:b+1], 206
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, whole))
			h.Del("Content-MD5")
		}
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	}
}

func (l *lake) list(w http.ResponseWriter, prefix, delimiter string) {
	var out listed
	var keys []string
	for k := range l.objects {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		if dir, _, deeper := strings.Cut(rest, "/"); deeper && delimiter == "/" {
			if one := (named{Name: prefix + dir + "/"}); !slices.Contains(out.Prefixes, one) {
				out.Prefixes = append(out.Prefixes, one)
			}
			continue
		}
		out.Blobs = append(out.Blobs, named{k, &props{l.at[k].UTC().Format(http.TimeFormat), etag(l.objects[k]), len(l.objects[k]), "BlockBlob"}})
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(out)
}

type signedIn string

func (s signedIn) GetToken(_ context.Context, o policy.TokenRequestOptions) (azcore.AccessToken, error) {
	if len(o.Scopes) != 1 || o.Scopes[0] != "https://storage.azure.com/.default" { // the only audience of OneLake
		return azcore.AccessToken{}, fmt.Errorf("the token was asked for %v", o.Scopes)
	}
	return azcore.AccessToken{Token: string(s), ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestFabric(t *testing.T) {
	l := &lake{blocks: map[string][]byte{}, objects: map[string][]byte{"dw.Lakehouse/Tables/dbo/mine/_delta_log/00000000000000000000.json": []byte("{}")}, at: map[string]time.Time{}}
	server := httptest.NewTLSServer(l)
	defer server.Close()
	set := connect.Settings{"workspace": "Sales Europe", "lakehouse": "dw", "seconds_between_versions": 0}
	open := func(as string) *fabric {
		f, err := oneLake(server.URL, set, signedIn(as), server.Client())
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	look := open(token)
	defer look.Close()
	shows := map[string]string{}
	for k, v := range want {
		shows[k] = v
	}
	shows["at"] = want["atz"] // Fabric does not show the type without a zone
	trial.Run(t, func() connect.Destination { return open(token) }, "sales", "orders", func(t *testing.T, target *connect.Target) map[string]map[string]string {
		return byID(t, rows(t, look.destination, target))
	}, shows)
	if len(l.odd) > 0 {
		t.Errorf("OneLake refuses %v", l.odd)
	}
	for k := range l.objects {
		if strings.Contains(k, "/Files/") {
			t.Errorf("%s is left", k)
		}
	}
	ctx := context.Background()
	if err := look.Prepare(ctx, trial.Target("sales", "or-ders")); err == nil {
		t.Error("a name that Fabric does not take was accepted")
	}
	var large []connect.Row
	for n := range 300_000 { // several blocks
		large = append(large, row(n, fmt.Sprintf("%x", md5.Sum([]byte(strconv.Itoa(n))))))
	}
	big := simple("big")
	ok(t, look.Prepare(ctx, big))
	ok(t, look.Apply(ctx, big, large))
	if n := len(rows(t, look.destination, big)); n != 300_000 || len(l.blocks) < 2 {
		t.Errorf("the large table has %d rows, from %d blocks", n, len(l.blocks))
	}
	bad := open("wrong")
	defer bad.Close()
	if err := bad.Check(ctx); err == nil || strings.Contains(err.Error(), "wrong") || strings.Contains(err.Error(), token) {
		t.Errorf("a wrong token: %v", err)
	}
	l.careless = true
	if err := look.Check(ctx); err == nil || !strings.Contains(err.Error(), "If-None-Match") {
		t.Errorf("a storage without conditional writes: %v", err)
	}
}

func TestFabricSettings(t *testing.T) {
	id := "0b1c2d3e-0000-4000-8000-123456789abc"
	for _, bad := range []connect.Settings{{"workspace": "a", "lakehouse": id}, {"workspace": "a/b", "lakehouse": "x"}, {"workspace": "a", "lakehouse": "x/../y"},
		{"workspace": "a", "lakehouse": "x", "region": "evil.example.com/"}, {"lakehouse": "x"}} {
		bad["sign_in"], bad["tenant_id"], bad["client_id"], bad["client_secret"] = "app registration", id, id, "canary"
		if d, err := openFabric(context.Background(), bad); err == nil || strings.Contains(err.Error(), "canary") {
			t.Errorf("%v %v", d, err)
		}
	}
	good := connect.Settings{"workspace": id, "lakehouse": id, "region": "westeurope", "sign_in": "app registration", "tenant_id": id, "client_id": id, "client_secret": "canary"}
	d, err := openFabric(context.Background(), good)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
}
