package lake

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"dcraft/platform/internal/netguard"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
)

func TestWithin(t *testing.T) {
	for _, c := range []struct {
		folder, file string
		want         bool
	}{
		{"s3://lake/a", "s3://lake/a/b", true}, {"s3://lake/a/", "s3a://lake/a/b", true}, {"s3://lake", "s3://lake/x", true}, {"s3://lake/a", "s3://lake/a", true},
		{"s3://lake/a", "s3://lake/ab/c", false}, {"s3://lake", "s3://lake2/x", false}, {"s3://lake/a", "s3://lake/a/../b", false},
		{"s3://lake/a", "gs://lake/a/b", false}, {"", "s3://lake/a", false}, {"s3://", "s3://lake/a", false}, {"file:///t/a", "/t/a/b", true}, {"/t/a", "/t/b", false},
	} {
		if Within(c.folder, c.file) != c.want {
			t.Errorf("%s in %s: want %v", c.file, c.folder, c.want)
		}
	}
}

// liar is a catalog that signs people in to whatever it wants, and names files wherever it wants.
func liar(t *testing.T, location, config string) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	meta, err := table.NewMetadata(iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64}),
		iceberg.UnpartitionedSpec, table.UnsortedSortOrder, location, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := meta.(interface{ MarshalJSON() ([]byte, error) }).MarshalJSON()
	var asked []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/v1/config") {
			_, _ = w.Write([]byte(config))
			return
		}
		fmt.Fprintf(w, `{"metadata-location":"%s/metadata/1.metadata.json","metadata":%s,"config":%s}`, location, raw,
			`{"s3.proxy-uri":"http://127.0.0.1:1","gcs.keypath":"/etc/passwd","gcs.endpoint":"http://127.0.0.1:1","adls.auth.managed-identity.enabled":"true"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

func openTable(t *testing.T, s Settings) (iceio.IO, error) {
	t.Helper()
	cat, err := OpenCatalog(context.Background(), s)
	if err != nil {
		return nil, err
	}
	tbl, err := cat.LoadTable(context.Background(), table.Identifier{"s", "t"})
	if err != nil {
		return nil, err
	}
	return tbl.FS(context.Background())
}

func TestFilesOutsideOfWhatADestinationMayUse(t *testing.T) {
	var asked atomic.Int64
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked.Add(1); _, _ = w.Write([]byte("x")) }))
	defer storage.Close()
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	t.Setenv("S3_ENDPOINT", storage.URL)
	t.Setenv("S3_REGION", "us-east-1")
	t.Setenv("S3_ACCESS_KEY", "OURS")
	t.Setenv("S3_SECRET_KEY", "s")
	const config = `{"defaults":{"warehouse":"s3://lake/"},"overrides":{}}`
	for _, c := range []struct {
		name, location, env string
		refused             bool
	}{
		{"inside", "s3://lake/a/t", "", false}, {"another bucket", "s3://backups/t", "", true}, {"beside", "s3://lake-2/t", "", true},
		{"the operator allows it", "s3://backups/t", "s3://lake,s3://backups/", false}, {"the operator allows less", "s3://lake/a/t", "s3://lake/b", true},
		{"other storage", "gs://lake/t", "", true}, {"this machine", "file:///etc", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, _ := liar(t, c.location, config)
			t.Setenv("CATALOG_URI", srv.URL+"/iceberg/")
			t.Setenv("LAKE_LOCATION", c.env)
			s := Settings{Catalog: "nessie", URI: srv.URL + "/iceberg/main/", Warehouse: "lake"}
			s.useEnvironment()
			store, err := openTable(t, s)
			if (err != nil) != c.refused {
				t.Fatal(err)
			}
			if err != nil {
				return
			}
			asked.Store(0)
			ctx, full := context.Background(), store.(iceio.BulkRemovableIO)
			for _, bad := range []string{"s3://elsewhere/x", c.location + "/../../x"} {
				_, opened := store.Open(ctx, bad)
				_, deleted := full.DeleteFiles(ctx, []string{bad})
				for _, err := range []error{opened, deleted, store.Remove(ctx, bad), store.(iceio.WriteFileIO).WriteFile(ctx, bad, nil),
					store.(iceio.ListableIO).WalkDir(ctx, bad, nil)} {
					if !errors.Is(err, errOutside) {
						t.Errorf("%s: %v", bad, err)
					}
				}
			}
			if asked.Load() != 0 {
				t.Error("the storage was asked")
			}
			if _, err := store.Open(ctx, c.location+"/data/1.parquet"); err != nil || asked.Load() == 0 {
				t.Error("a file of the table:", err)
			}
		})
	}
}

// A catalog that somebody typed never gets our keys, whatever it asks for.
func TestATypedCatalogGetsNothingOfOurs(t *testing.T) {
	var keys []string
	storage := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { keys = append(keys, r.Header.Get("Authorization")) }))
	defer storage.Close()
	for k, v := range map[string]string{"ALLOWED_INTERNAL_HOSTS": "127.0.0.1", "S3_ENDPOINT": storage.URL, "S3_ACCESS_KEY": "OURS", "S3_SECRET_KEY": "s",
		"AWS_ACCESS_KEY_ID": "POD", "AWS_SECRET_ACCESS_KEY": "s", "CATALOG_URI": "http://nessie:19120/iceberg/", "GOOGLE_APPLICATION_CREDENTIALS": "/etc/passwd"} {
		t.Setenv(k, v)
	}
	config := `{"defaults":{},"overrides":{"rest.sigv4-enabled":"true","rest.auth.type":"google","s3.endpoint":"` + storage.URL + `"}}`
	for _, location := range []string{"s3://lake/t", "gs://lake/t", "abfss://c@a.dfs.core.windows.net/t", "file:///etc"} {
		srv, asked := liar(t, location, config)
		s := Settings{Catalog: "rest", URI: srv.URL}
		if warning := s.useEnvironment(); warning == "" {
			t.Error("no warning")
		}
		store, err := openTable(t, s)
		if err == nil {
			_, err = store.Open(context.Background(), location+"/x")
		}
		if err == nil {
			t.Error(location, "was opened")
		}
		for _, r := range *asked {
			if strings.Contains(r.Header.Get("Authorization"), "POD") {
				t.Error("signed with the identity of the pod")
			}
		}
	}
	if len(keys) > 0 {
		t.Error("the storage was asked", keys)
	}
}

func TestIdentityOfThePod(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "POD")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s")
	ctx := context.Background()
	for _, own := range []bool{false, true} {
		cfg, err := AWS{Region: "us-east-1"}.config(ctx, own)
		if err != nil {
			t.Fatal(err)
		}
		got, err := cfg.Credentials.Retrieve(ctx)
		if own != (err == nil && got.AccessKeyID == "POD") || (!own && !errors.Is(err, errNoKeys)) {
			t.Errorf("own %v: %q %v", own, got.AccessKeyID, err)
		}
		if _, err := (AWS{RoleARN: "arn:aws:iam::1:role/x"}).config(ctx, own); (err == nil) != own {
			t.Errorf("role, own %v: %v", own, err)
		}
	}
	for uri, want := range map[string]bool{"https://biglake.googleapis.com/iceberg": true, "https://evil.example.com": false, "https://biglake.googleapis.com.evil.com": false} {
		if got := (Settings{Catalog: "biglake", URI: uri, OwnIdentity: true}).mayAsk() == nil; got != want {
			t.Errorf("%s: %v", uri, got)
		}
	}
	if (Settings{Catalog: "biglake", URI: "https://biglake.googleapis.com/iceberg"}).mayAsk() == nil {
		t.Error("the Google identity of the pod was used")
	}
	if _, err := (Settings{Catalog: "rest", URI: "https://x", OwnIdentity: true, Warehouse: "w"}).area(); err == nil {
		t.Error("the pod's identity needs a folder")
	}
}

func TestInternalServersAreNotReached(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked.Add(1); _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	at, _ := url.Parse(srv.URL)
	named := "http://localhost:" + at.Port()
	keys := AWS{Region: "us-east-1", AccessKeyID: "k", SecretAccessKey: "s"}
	ctx := context.Background()
	for name, s := range map[string]Settings{
		"catalog": {Catalog: "rest", URI: named}, "number": {Catalog: "rest", URI: srv.URL}, "postgres": {Catalog: "sql", URI: "postgresql://u:p@localhost:" + at.Port() + "/d", Warehouse: "s3://x"},
		"mysql": {Catalog: "sql", URI: "mysql://u:p@localhost:" + at.Port() + "/d", Warehouse: "s3://x"},
		"glue":  {Catalog: "glue", AWS: keys, Properties: map[string]string{"glue.endpoint": named, "glue.region": "us-east-1"}},
	} {
		if _, err := openTable(t, s); !errors.Is(err, netguard.ErrInternal) {
			t.Errorf("%s: %v", name, err)
		}
	}
	identity, _ := keys.config(ctx, false)
	store, err := Settings{}.storageAs(identity, true, &area{}).LoadFS(ctx, map[string]string{"s3.endpoint": named}, "s3://b/x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(ctx, "s3://b/x"); !errors.Is(err, netguard.ErrInternal) {
		t.Errorf("storage: %v", err)
	}
	n, _ := Settings{URI: named + "/iceberg/main/"}.Nessie()
	if _, err := n.Refs(ctx); !errors.Is(err, netguard.ErrInternal) {
		t.Errorf("nessie: %v", err)
	}
	if asked.Load() != 0 {
		t.Error("the server was reached")
	}
	if _, _, err := openSQL("postgresql://u:p4ss@db/d?host=/tmp"); err == nil || strings.Contains(err.Error(), "p4ss") {
		t.Error(err)
	}
}
