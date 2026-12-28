package lake

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

func TestSQLAddresses(t *testing.T) {
	for uri, want := range map[string]string{
		"postgresql+psycopg2://u:p%40ss@db:5432/cat?sslmode=disable": "postgres",
		"postgres://u:p@db/cat?sslmode=require":                      "postgres",
		"mysql+pymysql://u:p%40ss@db/cat?charset=utf8mb4":            "mysql",
		"mariadb://u:p@db:3307/cat?ssl_mode=REQUIRED":                "mysql",
	} {
		db, kind, err := openSQL(uri)
		if err != nil || string(kind) != want {
			t.Errorf("%s: %q, %v", uri, kind, err)
			continue
		}
		db.Close()
	}
	for _, uri := range []string{"sqlite:////tmp/x.db", "sqlite://h/x", "postgresql://u:geheim@db", "mysql://u:geheim@db/c?ssl_ca=/x", "://geheim", "postgresql://u:geheim@db:x/c"} {
		if _, _, err := openSQL(uri); err == nil || strings.Contains(err.Error(), "geheim") {
			t.Errorf("%s: %v", uri, err)
		}
	}
}

// The keys of a Glue destination are also for its files, long after the table was loaded.
func TestGlueReadsFilesWithTheDestinationsKeys(t *testing.T) {
	meta, err := table.NewMetadata(iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64}),
		iceberg.UnpartitionedSpec, table.UnsortedSortOrder, "s3://b/t", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := meta.(interface{ MarshalJSON() ([]byte, error) }).MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("X-Amz-Target"), "AWSGlue.") {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			_, _ = w.Write([]byte(`{"Table":{"Name":"t","DatabaseName":"s","TableType":"EXTERNAL_TABLE","Parameters":{"table_type":"ICEBERG","metadata_location":"s3://b/t/metadata/1.metadata.json"}}}`))
			return
		}
		_, credential, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
		key, _, _ := strings.Cut(credential, "/")
		keys = append(keys, key)
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	t.Setenv("AWS_ACCESS_KEY_ID", "pod")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "x")
	cat, err := OpenCatalog(context.Background(), Settings{Catalog: "glue", AWS: AWS{Region: "us-east-1", AccessKeyID: "theirs", SecretAccessKey: "x"},
		Properties: map[string]string{"glue.region": "us-east-1", "glue.endpoint": srv.URL, "s3.endpoint": srv.URL, "s3.force-virtual-addressing": "false"}})
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := cat.LoadTable(context.Background(), table.Identifier{"s", "t"})
	if err != nil {
		t.Fatal(err)
	}
	store, err := tbl.FS(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f, err := store.Open(context.Background(), "s3://b/t/data/1.parquet")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if len(keys) < 2 || strings.Contains(strings.Join(keys, ","), "pod") {
		t.Fatalf("keys used: %q", keys)
	}
}
