package lake

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	iceio "github.com/apache/iceberg-go/io"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func TestCopiesInTheSinkAreTheSame(t *testing.T) {
	for _, name := range []string{"storage.go", "sqlcatalog.go", "access.go"} {
		theirs, err := os.ReadFile("../../../cdc-sink-go/" + name)
		if err != nil {
			t.Skip("the sink is not beside this module")
		}
		ours, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		theirs = bytes.Replace(theirs, []byte(`"cdcsink/netguard"`), []byte(`"dcraft/platform/internal/netguard"`), 1)
		if !bytes.Equal(bytes.Replace(theirs, []byte("package main"), []byte("package lake"), 1), ours) {
			t.Errorf("%s differs from the sink's copy", name)
		}
	}
}

func TestStorageKeysAreNeverMixed(t *testing.T) {
	const here, there, catalog = "http://minio:9000", "https://other.example.com", "http://nessie:19120/iceberg/main/"
	env := map[string]string{"S3_ENDPOINT": here, "S3_REGION": "us-east-1", "S3_ACCESS_KEY": "ours", "S3_SECRET_KEY": "secret"}
	for _, c := range []struct {
		name          string
		s             Settings
		env           map[string]string
		key, endpoint string
		warned        bool
	}{
		{"nothing said", Settings{}, env, "ours", here, false},
		{"only a region", Settings{Properties: map[string]string{"s3.region": "eu-west-1"}}, env, "ours", here, false},
		{"only path style", Settings{Properties: map[string]string{"s3.force-virtual-addressing": "false"}}, env, "ours", here, false},
		{"only a time limit", Settings{Properties: map[string]string{"s3.connect-timeout": "5"}}, env, "ours", here, false},
		{"the same address", Settings{Properties: map[string]string{"s3.endpoint": here + "/"}}, env, "ours", here, false},
		{"another address", Settings{Properties: map[string]string{"s3.endpoint": there}}, env, "", there, true},
		{"another address, we have no keys either", Settings{Properties: map[string]string{"s3.endpoint": there}}, map[string]string{"S3_ENDPOINT": here}, "", there, false},
		{"own keys", Settings{AWS: AWS{AccessKeyID: "theirs"}}, env, "", "", false},
		{"own storage keys", Settings{Properties: map[string]string{"s3.access-key-id": "theirs"}}, env, "theirs", "", false},
		{"a role", Settings{AWS: AWS{RoleARN: "arn"}, Properties: map[string]string{"s3.force-virtual-addressing": "true"}}, env, "", "", false},
		{"the catalog gives access", Settings{OwnStorage: true}, env, "", "", false},
		{"nothing anywhere", Settings{}, nil, "", "", false},
		{"another catalog", Settings{URI: "http://nessie.example.com:19120/iceberg/"}, env, "", "", true},
		{"another port", Settings{URI: "http://nessie:19121/iceberg/"}, env, "", "", true},
		{"a SQL catalog", Settings{Catalog: "sql", URI: "postgresql://u:p@nessie:19120/db"}, env, "", "", true},
		{"Glue", Settings{Catalog: "glue", URI: "-"}, env, "", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []string{"S3_ENDPOINT", "S3_REGION", "S3_ACCESS_KEY", "S3_SECRET_KEY", "SINK_S3_COMPAT"} {
				t.Setenv(k, c.env[k])
			}
			t.Setenv("CATALOG_URI", "http://nessie:19120/iceberg/")
			if c.s.URI == "" {
				c.s.URI = catalog
			}
			warning := c.s.useEnvironment()
			if c.s.installation != (c.key == "ours" || c.name == "nothing anywhere") {
				t.Fatal("installation", c.s.installation)
			}
			if got := c.s.Properties; got["s3.access-key-id"] != c.key || got["s3.endpoint"] != c.endpoint || (warning != "") != c.warned {
				t.Fatalf("key %q, endpoint %q, warning %q", got["s3.access-key-id"], got["s3.endpoint"], warning)
			}
			if (c.s.Properties["s3.secret-access-key"] == "secret") != (c.key == "ours") {
				t.Fatal("the secret does not belong to the key")
			}
		})
	}
}

// plainS3 is a storage that takes files; confirm says whether it answers with the encryption it was asked for.
type plainS3 struct {
	mu      sync.Mutex
	confirm bool
	asked   []string // method, encryption and key of every write
}

func (p *plainS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	p.mu.Lock()
	defer p.mu.Unlock()
	starts := r.Method == http.MethodPost && r.URL.Query().Has("uploads")
	if (r.Method == http.MethodPut && !r.URL.Query().Has("partNumber")) || starts {
		sse := r.Header.Get("X-Amz-Server-Side-Encryption")
		p.asked = append(p.asked, r.Method+" "+sse+" "+r.Header.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"))
		if p.confirm {
			w.Header().Set("X-Amz-Server-Side-Encryption", sse)
		}
	}
	w.Header().Set("ETag", `"x"`)
	switch {
	case starts:
		_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>`))
	case r.Method == http.MethodPost:
		_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><ETag>"x"</ETag></CompleteMultipartUploadResult>`))
	case r.Method == http.MethodGet:
		w.Header().Set("X-Amz-Server-Side-Encryption", "aws:kms")
		_, _ = w.Write([]byte("{}"))
	}
}

func openStore(t *testing.T, p *plainS3, bucket string, e Encryption) iceio.WriteFileIO {
	t.Helper()
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	identity := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("k", "s", "")}
	if err := e.apply(&identity); err != nil {
		t.Fatal(err)
	}
	at, _ := url.Parse("s3://" + bucket + "/x")
	store, err := Settings{}.storageAs(identity, true, &area{}).LoadFS(context.Background(), map[string]string{"s3.endpoint": srv.URL}, at.String())
	if err != nil {
		t.Fatal(err)
	}
	return store.(iceio.WriteFileIO)
}

func TestEncryptionIsAskedForAndConfirmed(t *testing.T) {
	ctx := context.Background()
	small, large := []byte("rows"), bytes.Repeat([]byte("x"), 12<<20)
	for _, c := range []struct {
		e    Encryption
		want string
	}{{Encryption{Type: "sse-s3"}, "AES256 "}, {Encryption{Type: "sse-kms", KMSKeyID: "key-1"}, "aws:kms key-1"},
		{Encryption{Type: "dsse-kms", KMSKeyID: "key-1"}, "aws:kms:dsse key-1"}, {Encryption{}, " "}} {
		p := &plainS3{confirm: true}
		store := openStore(t, p, "good", c.e)
		for name, data := range map[string][]byte{"small": small, "large": large} {
			if err := store.WriteFile(ctx, "s3://good/"+name, data); err != nil {
				t.Fatalf("%v, %s file: %v", c.e, name, err)
			}
		}
		if len(p.asked) != 2 {
			t.Fatalf("%v: %q", c.e, p.asked)
		}
		for _, got := range p.asked {
			if _, sse, _ := strings.Cut(got, " "); sse != c.want {
				t.Errorf("%v: asked for %q, want %q", c.e, sse, c.want)
			}
		}
		if got, err := EncryptionOf(ctx, store, "s3://good/v1.metadata.json"); err != nil || got != "aws:kms" || c.e.Confirms(got) != (c.e.Type == "" || c.e.Type == "sse-kms") {
			t.Errorf("%v: stored as %q, %v", c.e, got, err)
		}
	}
}

func TestStorageThatDoesNotEncryptIsRefused(t *testing.T) {
	p := &plainS3{}
	store := openStore(t, p, "plain", Encryption{Type: "sse-s3"})
	for range 3 {
		if err := store.WriteFile(context.Background(), "s3://plain/a", []byte("rows")); err == nil || !strings.Contains(err.Error(), "does not confirm the encryption") {
			t.Fatalf("got %v", err)
		}
	}
	if len(p.asked) != 1 {
		t.Fatalf("%d files were written without encryption", len(p.asked))
	}
	if (Encryption{Type: "sse-kms"}).apply(&aws.Config{}) == nil || (Encryption{Type: "none"}).apply(&aws.Config{}) == nil {
		t.Fatal("a missing key and an unknown kind must be refused")
	}
}
