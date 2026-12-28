package upkeep

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// bucket is a small S3: one bucket "b" with files of a given age.
type bucket struct {
	files map[string][]byte
	age   map[string]time.Duration // 30 days when not said
}

func (b *bucket) at(name string) time.Time {
	if age, ok := b.age[name]; ok {
		return time.Now().Add(-age)
	}
	return time.Now().Add(-30 * day)
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/b"), "/")
	switch {
	case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
		var in struct {
			Object []struct{ Key string }
		}
		_ = xml.NewDecoder(r.Body).Decode(&in)
		_, _ = io.WriteString(w, "<DeleteResult>")
		for _, o := range in.Object {
			delete(b.files, o.Key)
			fmt.Fprintf(w, "<Deleted><Key>%s</Key></Deleted>", o.Key)
		}
		_, _ = io.WriteString(w, "</DeleteResult>")
	case r.Method == http.MethodDelete:
		delete(b.files, key)
		w.WriteHeader(http.StatusNoContent)
	case key == "":
		_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated>")
		prefix, folders := r.URL.Query().Get("prefix"), map[string]bool{}
		for _, name := range slices.Sorted(maps.Keys(b.files)) {
			rest, ok := strings.CutPrefix(name, prefix)
			if dir, _, deeper := strings.Cut(rest, "/"); ok && deeper && r.URL.Query().Get("delimiter") == "/" {
				if !folders[dir] {
					fmt.Fprintf(w, "<CommonPrefixes><Prefix>%s%s/</Prefix></CommonPrefixes>", prefix, dir)
				}
				folders[dir] = true
			} else if ok {
				fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>%s</LastModified><ETag>x</ETag></Contents>",
					name, len(b.files[name]), b.at(name).UTC().Format(time.RFC3339))
			}
		}
		_, _ = io.WriteString(w, "</ListBucketResult>")
	default:
		raw, ok := b.files[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Last-Modified", b.at(key).UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(raw)
		}
	}
}

func emptyTable(t *testing.T, location string) []byte {
	t.Helper()
	meta, err := table.NewMetadata(iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64}),
		iceberg.UnpartitionedSpec, table.UnsortedSortOrder, location, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The catalog may be a server that somebody typed. Whatever it says about a table, files of others stay.
func TestUnusedFilesWithACatalogThatLies(t *testing.T) {
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	mine, victim, inside := emptyTable(t, "s3://b/ns/mine"), emptyTable(t, "s3://b/ns/victim"), emptyTable(t, "s3://b/ns/mine/nested")
	moved := func(raw []byte, to string) []byte {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["location"] = to
		out, _ := json.Marshal(m)
		return out
	}
	const mineAt, victimAt = "ns/mine/metadata/1.metadata.json", "ns/victim/metadata/1.metadata.json"
	for _, c := range []struct {
		name, at string // of the metadata file
		meta     []byte
		more     map[string][]byte
		age      map[string]time.Duration
		want     string // the refusal; empty when unused files leave
	}{
		{name: "honest", at: mineAt, meta: mine},
		{name: "a whole bucket", at: mineAt, meta: moved(mine, "s3://b"), want: "no folder of its own"},
		{name: "a whole bucket, with a slash", at: mineAt, meta: moved(mine, "s3://b//"), want: "no folder of its own"},
		{name: "the folder above", at: mineAt, meta: moved(mine, "s3://b/ns"), want: "do not say the same"},
		{name: "the folder above, and the file agrees", at: mineAt, meta: moved(mine, "s3://b/ns"), more: map[string][]byte{mineAt: moved(mine, "s3://b/ns")}, want: "another table"},
		{name: "somebody's folder", at: mineAt, meta: moved(mine, "s3://b/ns/victim"), want: "not in the table's folder"},
		{name: "somebody's folder and file", at: victimAt, meta: moved(mine, "s3://b/ns/victim"), want: "do not say the same"},
		{name: "an old version of somebody's table", at: victimAt, meta: victim, more: map[string][]byte{"ns/victim/metadata/2.metadata.json": victim},
			age: map[string]time.Duration{"ns/victim/metadata/2.metadata.json": 5 * day}, want: "newer versions"},
		{name: "a table inside", at: mineAt, meta: mine, more: map[string][]byte{"ns/mine/nested/metadata/1.metadata.json": inside}, want: "another table"},
		{name: "no such file", at: "ns/mine/metadata/9.metadata.json", meta: mine, want: "read the table's metadata file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := &bucket{age: c.age, files: map[string][]byte{mineAt: mine, victimAt: victim, "ns/mine/data/unused.parquet": []byte("x"),
				"ns/mine/data/new.parquet": []byte("x"), "ns/victim/data/1.parquet": []byte("x"), "ns/mine-2/data/1.parquet": []byte("x"), "letter.txt": []byte("x")}}
			maps.Copy(store.files, c.more)
			if store.age == nil {
				store.age = map[string]time.Duration{}
			}
			store.age["ns/mine/data/new.parquet"] = time.Hour
			before := maps.Clone(store.files)
			s3 := httptest.NewServer(store)
			defer s3.Close()
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/lake/destinations/"):
					_ = json.NewEncoder(w).Encode(lake.Settings{Catalog: "rest", URI: srv.URL + "/catalog", AWS: lake.AWS{Region: "us-east-1", AccessKeyID: "k", SecretAccessKey: "s"},
						Properties: map[string]string{"s3.endpoint": s3.URL}})
				case strings.HasSuffix(r.URL.Path, "/tables/t"):
					fmt.Fprintf(w, `{"metadata-location":"s3://b/%s","metadata":%s}`, c.at, c.meta)
				default:
					_, _ = io.WriteString(w, `{"defaults":{},"overrides":{}}`)
				}
			}))
			defer srv.Close()
			client := cp.New(srv.URL, "x")
			h := &handlers{cp: client, lake: lake.New(client)}
			ref, dest := "s.t", "d"
			_, err := h.removeOrphans(context.Background(), &contract.Job{ID: "j", Kind: "remove_orphans", TableRef: &ref, DestinationID: &dest})
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				delete(before, "ns/mine/data/unused.parquet")
			} else if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
			if got, want := slices.Sorted(maps.Keys(store.files)), slices.Sorted(maps.Keys(before)); !slices.Equal(got, want) {
				t.Errorf("left %q, want %q", got, want)
			}
		})
	}
}

func TestDeleteAllStaysInTheFolder(t *testing.T) {
	f := newFakeNessie(t)
	f.write(day)
	res := &removedResult{}
	before := f.disk()
	files := map[string]int64{f.folder + "/../other/x.parquet": 1}
	for name := range before {
		files[name] = 1
	}
	if err := deleteAll(context.Background(), f.w.Table(t), files, res); err == nil || res.Files != 0 || !maps.Equal(before, f.disk()) {
		t.Fatal("deleted", res, err)
	}
}
