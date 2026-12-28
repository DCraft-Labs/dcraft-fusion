package lake

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	iceio "github.com/apache/iceberg-go/io"
)

// The three servers answer as the documentation of S3, Google Cloud Storage and Azure Blob Storage says.

const kmsKey = "arn:aws:kms:us-east-1:1:key/k"

func fakeS3(w http.ResponseWriter, r *http.Request, set map[string]string) {
	w.Header().Set("Content-Type", "application/xml")
	switch {
	case r.URL.Query().Has("versioning"):
		_, _ = io.WriteString(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)
	case r.Method == http.MethodGet:
		fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated>
			<Contents><Key>t/data/a b.parquet</Key><Size>9</Size><LastModified>2020-01-01T00:00:00Z</LastModified><ETag>"e"</ETag><StorageClass>GLACIER_IR</StorageClass></Contents>
			<Contents><Key>t/data/c.parquet</Key><Size>9</Size><LastModified>2020-01-01T00:00:00Z</LastModified><ETag>"e"</ETag></Contents></ListBucketResult>`)
	case strings.HasSuffix(r.URL.Path, "/gone.parquet"):
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodHead:
		w.Header().Set("ETag", `"e"`)
		w.Header().Set("Content-Length", "9")
		if strings.HasSuffix(r.URL.Path, "/large.parquet") {
			w.Header().Set("Content-Length", fmt.Sprint(int64(maxCopy)+1))
		}
		w.Header().Set("x-amz-server-side-encryption", "aws:kms")
		w.Header().Set("x-amz-server-side-encryption-aws-kms-key-id", kmsKey)
	case r.Header.Get("x-amz-copy-source-if-match") != `"e"` || r.Header.Get("x-amz-metadata-directive") != "COPY" ||
		r.Header.Get("x-amz-server-side-encryption-aws-kms-key-id") != kmsKey || r.Header.Get("x-amz-copy-source") != strings.TrimPrefix(r.URL.EscapedPath(), "/"):
		w.WriteHeader(http.StatusBadRequest)
	case r.Header.Get("x-amz-storage-class") == "ONEZONE_IA": // as a store that does not have it
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `<Error><Code>InvalidStorageClass</Code><Message>no</Message></Error>`)
	default:
		set[r.URL.Path] = r.Header.Get("x-amz-storage-class")
		_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"e"</ETag></CopyObjectResult>`)
	}
}

func fakeGCS(w http.ResponseWriter, r *http.Request, set map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/storage/v1")
	const file = `"name":"t/data/a b.parquet","bucket":"b","size":"9","updated":"2020-01-01T00:00:00Z","generation":"7","storageClass":"NEARLINE","kmsKeyName":"projects/p/k/cryptoKeyVersions/3"`
	switch {
	case strings.Contains(path, "gone"):
		w.WriteHeader(http.StatusNotFound)
	case path == "/b/b":
		_, _ = io.WriteString(w, `{"name":"b","softDeletePolicy":{"retentionDurationSeconds":"604800"}}`)
	case path == "/b/b/o":
		_, _ = io.WriteString(w, `{"items":[{`+file+`}]}`)
	case strings.Contains(path, "/rewriteTo/"):
		var body strings.Builder
		_, _ = io.Copy(&body, r.Body)
		if q := r.URL.Query(); q.Get("ifGenerationMatch") != "7" || q.Get("destinationKmsKeyName") != "projects/p/k" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		set[path] = body.String()
		_, _ = io.WriteString(w, `{"done":true,"resource":{`+file+`}}`)
	default:
		_, _ = io.WriteString(w, `{`+file+`}`)
	}
}

func fakeAzure(w http.ResponseWriter, r *http.Request, set map[string]string) {
	w.Header().Set("Content-Type", "application/xml")
	switch {
	case strings.Contains(r.URL.Path, "gone"):
		w.Header().Set("x-ms-error-code", "BlobNotFound")
		w.WriteHeader(http.StatusNotFound)
	case r.URL.Query().Get("comp") == "tier":
		set[r.URL.Path] = r.Header.Get("x-ms-access-tier")
	case r.URL.Query().Get("comp") == "list":
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><EnumerationResults ContainerName="c"><Blobs><Blob><Name>t/data/a b.parquet</Name><Properties>
			<Last-Modified>Wed, 01 Jan 2020 00:00:00 GMT</Last-Modified><Content-Length>9</Content-Length><BlobType>BlockBlob</BlobType><AccessTier>Cool</AccessTier></Properties></Blob></Blobs><NextMarker/></EnumerationResults>`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestStorageClasses(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, folder, class, listed, want string
		keeps                             bool
		answer                            func(http.ResponseWriter, *http.Request, map[string]string)
		props                             func(url string) map[string]string
	}{
		{name: "s3", folder: "s3://b/t", class: "STANDARD_IA", listed: "GLACIER_IR", want: "STANDARD_IA", keeps: true, answer: fakeS3, props: func(url string) map[string]string {
			return map[string]string{iceio.S3EndpointURL: url, iceio.S3AccessKeyID: "k", iceio.S3SecretAccessKey: "s", iceio.S3Region: "us-east-1"}
		}},
		{name: "gcs", folder: "gs://b/t", class: "COLDLINE", listed: "NEARLINE", want: `"storageClass":"COLDLINE"`, keeps: true, answer: fakeGCS, props: func(url string) map[string]string {
			return map[string]string{iceio.GCSEndpoint: url + "/storage/v1/", iceio.GCSNoAuth: "true"}
		}},
		{name: "azure", folder: "abfss://c@acc.dfs.core.windows.net/t", class: "Cold", listed: "Cool", want: "Cold", answer: fakeAzure, props: func(url string) map[string]string {
			return map[string]string{iceio.ADLSEndpoint: strings.TrimPrefix(url, "http://"), iceio.ADLSProtocol: "http",
				iceio.ADLSSharedKeyAccountName: "acc", iceio.ADLSSharedKeyAccountKey: base64.StdEncoding.EncodeToString([]byte("k"))}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			set := map[string]string{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { c.answer(w, r, set) }))
			defer srv.Close()
			store, err := iceio.LoadFS(ctx, c.props(srv.URL), c.folder)
			if err != nil {
				t.Fatal(err)
			}
			err = store.(iceio.ListableIO).WalkDir(ctx, c.folder+"/data", func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				info, _ := d.Info()
				if provider, class := ClassOf(info); provider != c.name || (strings.Contains(path, "a b") && class != c.listed) || class == "" {
					t.Errorf("%s: %s %s", path, provider, class)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, offline := range []string{"DEEP_ARCHIVE", "Archive", "nonsense"} {
				if _, err := newMover(ctx, store, c.folder, offline); !errors.Is(err, ErrNoClasses) {
					t.Errorf("%s: %v", offline, err)
				}
			}
			m, err := newMover(ctx, store, c.folder, c.class)
			if err != nil {
				t.Fatal(err)
			}
			if m.Provider != c.name || m.KeepsCopies == nil || *m.KeepsCopies != c.keeps {
				t.Errorf("%+v", m)
			}
			if err := m.Move(ctx, c.folder+"/data/a b.parquet"); err != nil {
				t.Fatal(err)
			}
			if len(set) != 1 {
				t.Fatalf("%q", set)
			}
			for path, got := range set {
				if !strings.Contains(path, "/t/data/a b.parquet") || !strings.Contains(got, c.want) {
					t.Errorf("%s: %s", path, got)
				}
			}
			if err := m.Move(ctx, c.folder+"/data/gone.parquet"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("gone: %v", err)
			}
			if err := m.Move(ctx, c.folder+"-2/data/x.parquet"); !errors.Is(err, errOutside) {
				t.Errorf("outside: %v", err)
			}
			if c.name != "s3" {
				return
			}
			if err := m.Move(ctx, c.folder+"/data/large.parquet"); !errors.Is(err, ErrTooLarge) {
				t.Errorf("large: %v", err)
			}
			if m, err = newMover(ctx, store, c.folder, "ONEZONE_IA"); err != nil {
				t.Fatal(err)
			}
			if err := m.Move(ctx, c.folder+"/data/a b.parquet"); !errors.Is(err, ErrNoClasses) {
				t.Errorf("a store without this class: %v", err)
			}
			if _, err := newMover(ctx, &fencedIO{nil, newArea("s3://b/other")}, c.folder, c.class); !errors.Is(err, errOutside) {
				t.Errorf("fenced: %v", err)
			}
		})
	}
}

// With a real S3 server that has a second class, such as MinIO: LAKE_CLASS_S3 holds the properties, "folder" and "class".
func TestMoveOnARealServer(t *testing.T) {
	var props map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("LAKE_CLASS_S3")), &props); err != nil {
		t.Skip("LAKE_CLASS_S3 is not set")
	}
	ctx, folder, file := context.Background(), props["folder"], props["folder"]+"/data/a b=1.parquet"
	store, err := iceio.LoadFS(ctx, props, folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.(iceio.WriteFileIO).WriteFile(ctx, file, []byte("content")); err != nil {
		t.Fatal(err)
	}
	m, err := newMover(ctx, store, folder, props["class"])
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Move(ctx, file); err != nil {
		t.Fatal(err)
	}
	seen := 0
	err = store.(iceio.ListableIO).WalkDir(ctx, folder, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, _ := d.Info()
		if _, class := ClassOf(info); class != props["class"] {
			t.Errorf("class %s", class)
		}
		seen++
		return nil
	})
	if raw, readErr := store.(iceio.ReadFileIO).ReadFile(ctx, file); err != nil || readErr != nil || string(raw) != "content" || seen != 1 {
		t.Errorf("%q, %d files, %v, %v", raw, seen, err, readErr)
	}
	m.class = "GLACIER_IR"
	if err := m.Move(ctx, file); !errors.Is(err, ErrNoClasses) {
		t.Errorf("a class that the server does not have: %v", err)
	}
	if m.KeepsCopies == nil || *m.KeepsCopies {
		t.Error("the bucket keeps no copies")
	}
}
