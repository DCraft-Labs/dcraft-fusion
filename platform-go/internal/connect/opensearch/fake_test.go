package opensearch

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/opensearch/fake"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/searchtest"
	"dcraft/platform/internal/connect/vectors/storetest"
)

func TestAgainstTheDocumentation(t *testing.T) {
	for _, kind := range []*Kind{openSearch, elasticsearch} {
		t.Run(kind.Title, func(t *testing.T) { against(t, kind) })
	}
}

func against(t *testing.T, kind *Kind) {
	f, e := fake.New(), storetest.NewEmbeds(t)
	f.Elastic = kind == elasticsearch
	server := httptest.NewServer(f)
	defer server.Close()
	own := connect.Settings{"url": server.URL, "auth": "none"}
	storetest.Run(t, e, own, func(s connect.Settings) (connect.Destination, error) {
		return vectors.New(context.Background(), s, kind.Open)
	}, func(table string) (out []storetest.Found) {
		for _, d := range f.Docs(name(storetest.Schema + "." + table)) {
			out = append(out, storetest.Found{Text: d[vectors.FieldText].(string), Owner: d["owner"].(string),
				Readers: storetest.List(d[vectors.FieldReaders], ""), Limited: storetest.List(d[vectors.FieldLimited], "")})
		}
		return out
	})
	searchtest.Run(t, e, own, kind.Open, f.Refresh)
	searchtest.Forms(t, e, own, kind.Open, f.Refresh)
	if p := f.Problems(); p != "" {
		t.Fatal(p)
	}
}

func TestTheOtherProductIsRefused(t *testing.T) {
	f := fake.New()
	server := httptest.NewServer(f)
	defer server.Close()
	for _, elastic := range []bool{false, true} {
		f.Elastic = elastic
		for _, kind := range []*Kind{openSearch, elasticsearch} {
			s, err := kind.Open(context.Background(), connect.Settings{"url": server.URL, "auth": "none", "allow_http": true}, vectors.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Check(context.Background()); (err == nil) != (elastic == (kind == elasticsearch)) {
				t.Errorf("%s with elastic=%v: %v", kind.Title, elastic, err)
			}
			_ = s.Close()
		}
	}
	for version, fine := range map[string]bool{"8.11.4": false, "8.12.0": true, "9.6.0": true} {
		var major, minor int
		_, _ = fmt.Sscanf(version, "%d.%d", &major, &minor)
		a := About{Tagline: "You Know, for Search"}
		if err := elasticsearch.Version(a, major, minor); (err == nil) != fine {
			t.Errorf("version %s: %v", version, err)
		}
		if a.Version.Flavor = "serverless"; elasticsearch.Version(a, major, minor) == nil {
			t.Error("the serverless kind was taken")
		}
	}
}
