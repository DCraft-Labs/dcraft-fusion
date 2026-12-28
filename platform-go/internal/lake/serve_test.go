package lake

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"dcraft/platform/internal/cp"
)

func TestTheControlPlaneReadsOnlyFilesOfTheTable(t *testing.T) {
	var asked atomic.Int64
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		switch {
		case r.Method != http.MethodGet && r.Method != http.MethodHead:
			t.Error("the storage was changed:", r.Method)
		case strings.HasSuffix(r.URL.Path, "/gone.avro"):
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
		case strings.HasSuffix(r.URL.Path, "/shut.avro"):
			w.WriteHeader(http.StatusForbidden)
		default:
			_, _ = w.Write([]byte("rows of " + r.URL.Path))
		}
	}))
	defer storage.Close()
	catalog, _ := liar(t, "s3://lake/a/t", `{"defaults":{"warehouse":"s3://lake/"},"overrides":{}}`)
	for k, v := range map[string]string{"ALLOWED_INTERNAL_HOSTS": "127.0.0.1", "S3_ENDPOINT": storage.URL, "S3_REGION": "us-east-1", "S3_ACCESS_KEY": "OURS",
		"S3_SECRET_KEY": "hidden-secret", "SINK_S3_COMPAT": "1", "LAKE_LOCATION": "", "CATALOG_URI": catalog.URL + "/iceberg/"} {
		t.Setenv(k, v)
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := Settings{Catalog: "nessie", URI: catalog.URL + "/iceberg/main/", Warehouse: "lake"}
		switch {
		case strings.HasSuffix(r.URL.Path, "/theirs"):
			s.AWS = AWS{AccessKeyID: "THEIRS", SecretAccessKey: "x"}
		case !strings.HasSuffix(r.URL.Path, "/ours"):
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(s)
	}))
	defer control.Close()
	srv := httptest.NewServer(FileHandler(New(cp.New(control.URL, "word")), "word"))
	defer srv.Close()

	const file = "s3://lake/a/t/metadata/1.avro"
	for _, c := range []struct {
		name, token, destination, file string
		status                         int
		says                           string
		reaches                        bool // the storage
	}{
		{"a file of the table", "word", "ours", file, 200, "rows of /lake/a/t/metadata/1.avro", true},
		{"no token", "", "ours", file, 401, "not allowed", false},
		{"another token", "words", "ours", file, 401, "not allowed", false},
		{"a file of another table", "word", "ours", "s3://lake/a/other/1.avro", 403, "outside its own folder", false},
		{"a name that begins the same", "word", "ours", "s3://lake/a/t2/1.avro", 403, "outside its own folder", false},
		{"a way out of the folder", "word", "ours", "s3://lake/a/t/../other/1.avro", 403, "outside its own folder", false},
		{"a file of this machine", "word", "ours", "/etc/passwd", 403, "outside its own folder", false},
		{"a destination with keys of its own", "word", "theirs", file, 403, "does not use the storage of this installation", false},
		{"an unknown destination", "word", "nobody", file, 502, "did not give the file", false},
		{"a file that is gone", "word", "ours", "s3://lake/a/t/gone.avro", 404, "changed while", true},
		{"a storage that refuses", "word", "ours", "s3://lake/a/t/shut.avro", 502, "did not give the file", true},
		{"nothing asked", "word", "ours", "", 400, "not valid", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			asked.Store(0)
			body, _ := json.Marshal(fileQuestion{c.destination, "s.t", c.file})
			r, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/lake/file", strings.NewReader(string(body)))
			r.Header.Set("X-Worker-Token", c.token)
			res, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			got, _ := io.ReadAll(res.Body)
			if res.StatusCode != c.status || !strings.Contains(string(got), c.says) {
				t.Errorf("%d %s", res.StatusCode, got)
			}
			if (asked.Load() > 0) != c.reaches {
				t.Errorf("the storage was asked %d times", asked.Load())
			}
			for _, secret := range []string{"OURS", "hidden-secret", "127.0.0.1"} {
				if strings.Contains(string(got), secret) {
					t.Error("the answer says", secret)
				}
			}
		})
	}
	closed := httptest.NewRecorder()
	FileHandler(New(nil), "").ServeHTTP(closed, httptest.NewRequest(http.MethodPost, "/v1/lake/file", strings.NewReader("{}")))
	if closed.Code != http.StatusUnauthorized {
		t.Error("without a token set, everybody gets in:", closed.Code)
	}
}
