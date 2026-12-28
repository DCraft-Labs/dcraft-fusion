// Package opensearch keeps pieces of text with their embeddings in OpenSearch or Elasticsearch: one
// index per table and one for its records. What sets the two apart is in Kind.
package opensearch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func init() { openSearch.Register("opensearch") }

const mostName = 200 // bytes; OpenSearch and Elasticsearch allow 255

type object = map[string]any

// Kind is what sets OpenSearch and Elasticsearch apart. All the rest is the same for both.
type Kind struct {
	Title string
	// Version refuses a server that is something else, or too old.
	Version func(about About, major, minor int) error
	// Settings are for a new index with pieces.
	Settings func(major, minor int) map[string]any
	Vector   func(p *vectors.Place) map[string]any
	// Holds reads back what Vector made. metric is the name that the product uses.
	Holds func(f Field) (dims int, metric string, ok bool)
	// Metric is that name for one of our distances.
	Metric map[string]string
	Near   func(q vectors.Query, filter any) map[string]any
	Dims   int // the most that an index takes
}

// About is how a server introduces itself.
type About struct {
	Tagline string `json:"tagline"`
	Version struct {
		Distribution string `json:"distribution"`
		Number       string `json:"number"`
		Flavor       string `json:"build_flavor"`
	} `json:"version"`
}

// Register makes the kind known as a destination and for scans.
func (k *Kind) Register(name string) {
	vectors.Register(name, k.Open)
	vectors.RegisterSampler(name, k.sample)
}

var openSearch = &Kind{Title: "OpenSearch", Dims: 16_000,
	Version: func(a About, major, minor int) error {
		if a.Version.Distribution != "opensearch" {
			return errors.New("this server does not say that it is OpenSearch. For Elasticsearch there is a destination of its own; the compatibility mode that hides the version is not supported")
		}
		if major < 2 || major == 2 && minor < 9 {
			return errors.New("this OpenSearch is too old; version 2.9 or newer is needed")
		}
		return nil
	},
	Settings: func(major, _ int) map[string]any {
		out := object{"index.knn": true}
		if major >= 3 {
			// Rights change without the embedding: OpenSearch then reads the old document again,
			// so the embedding has to be in it and not be put together from other files.
			out["index.knn.derived_source.enabled"] = false
		}
		return out
	},
	Metric: map[string]string{"cosine": "cosinesimil", "dot": "innerproduct", "l2": "l2"},
	// Lucene filters during the search, so a person with few documents still gets results.
	Vector: func(p *vectors.Place) map[string]any {
		return object{"type": "knn_vector", "dimension": p.Dims,
			"method": object{"name": "hnsw", "engine": "lucene", "space_type": map[string]string{"cosine": "cosinesimil", "dot": "innerproduct", "l2": "l2"}[p.Metric]}}
	},
	Holds: func(f Field) (int, string, bool) {
		return f.Dimension, cmp.Or(f.Method.SpaceType, f.SpaceType), f.Type == "knn_vector"
	},
	// The filter inside "knn" is applied while the nearest are looked for. Outside it would only
	// thin out the nearest of all documents.
	Near: func(q vectors.Query, filter any) map[string]any {
		return object{"knn": object{vectors.FieldVector: object{"vector": q.Vector, "k": q.Limit, "filter": filter}}}
	},
}

type store struct {
	kind         *Kind
	cfg          vectors.Config
	api          *vectors.API
	major, minor int // version of the server, once it is known
}

func (k *Kind) connect(s connect.Settings) (*vectors.API, error) {
	if err := s.Need("url"); err != nil {
		return nil, err
	}
	tlsConfig, err := vectors.TLS(s.Str("ca_certificate"), s.Bool("verify_tls", true))
	if err != nil {
		return nil, err
	}
	head := http.Header{}
	switch s.Str("auth") {
	case "api_key":
		if err := s.Need("api_key"); err != nil {
			return nil, err
		}
		head.Set("Authorization", "ApiKey "+s.Str("api_key"))
	case "none":
	default:
		if err := s.Need("user", "password"); err != nil {
			return nil, err
		}
		r := http.Request{Header: head}
		password, _ := s["password"].(string)
		r.SetBasicAuth(s.Str("user"), password)
	}
	return vectors.NewAPI(k.Title, s.Str("url"), s.Bool("allow_http", false), head, tlsConfig)
}

func (k *Kind) Open(_ context.Context, s connect.Settings, c vectors.Config) (vectors.Store, error) {
	api, err := k.connect(s)
	if err != nil {
		return nil, err
	}
	return &store{kind: k, cfg: c, api: api}, nil
}

func (s *store) Close() error { s.api.Close(); return nil }

// name makes an index name: lower case, without the characters that OpenSearch refuses. A hash
// keeps two tables apart whose names become the same.
func name(full string) string {
	safe := strings.Map(func(r rune) rune {
		if r <= ' ' || strings.ContainsRune(`:"*+/\|?#><,`, r) {
			return '_'
		}
		return r
	}, strings.ToLower(full))
	if strings.ContainsAny(safe[:1], "_-.") {
		safe = "t" + safe
	}
	return vectors.Safe(full, safe, mostName)
}

func pieces(p *vectors.Place) string  { return name(p.Name()) }
func records(p *vectors.Place) string { return name(vectors.RecordsOf(p.Name())) }

// admin is for calls without rows; their errors may be shown in full.
func (s *store) admin(ctx context.Context, method, at string, query url.Values, in, out any) error {
	_, err := s.api.Do(ctx, method, at, query, in, out)
	return vectors.Explain(err)
}

func (s *store) Check(ctx context.Context) error {
	var out About
	if err := s.admin(ctx, http.MethodGet, "/", nil, nil, &out); err != nil {
		return err
	}
	n, _ := fmt.Sscanf(out.Version.Number, "%d.%d", &s.major, &s.minor)
	err := s.kind.Version(out, s.major, s.minor)
	if err == nil && n != 2 {
		err = fmt.Errorf("%s did not say its version", s.kind.Title)
	}
	if err != nil {
		return connect.Fatal(err)
	}
	return nil
}

// Field is one entry of a mapping.
type Field struct {
	Type      string `json:"type"`
	Dimension int    `json:"dimension"` // OpenSearch
	SpaceType string `json:"space_type"`
	Method    struct {
		SpaceType string `json:"space_type"`
	} `json:"method"`
	Dims       int    `json:"dims"` // Elasticsearch
	Similarity string `json:"similarity"`
}

func (s *store) mapping(ctx context.Context, index string) (map[string]Field, error) {
	var out map[string]struct {
		Mappings struct {
			Properties map[string]Field `json:"properties"`
		} `json:"mappings"`
	}
	err := s.admin(ctx, http.MethodGet, "/"+index+"/_mapping", nil, nil, &out)
	if vectors.Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, i := range out {
		if i.Mappings.Properties == nil {
			return map[string]Field{}, nil
		}
		return i.Mappings.Properties, nil
	}
	return nil, nil
}

// create makes an index; it does no harm when a try before this one made it.
func (s *store) create(ctx context.Context, index string, settings, properties object) error {
	settings["index.merge.policy.expunge_deletes_allowed"] = 0 // see Purge
	err := s.admin(ctx, http.MethodPut, "/"+index, nil, object{"settings": settings, "mappings": object{"dynamic": false, "properties": properties}}, nil)
	var r *vectors.Refused
	if errors.As(err, &r) && r.Kind == "resource_already_exists_exception" {
		return nil
	}
	return err
}

func (s *store) Create(ctx context.Context, p *vectors.Place) error {
	if s.major == 0 {
		if err := s.Check(ctx); err != nil {
			return err
		}
	}
	have, err := s.mapping(ctx, records(p))
	if err != nil {
		return err
	}
	if have == nil {
		err := s.create(ctx, records(p), object{}, object{fieldID: object{"type": "keyword"},
			vectors.FieldFind: object{"type": "keyword"}, vectors.FieldBody: object{"type": "keyword", "index": false, "doc_values": false}})
		if err != nil {
			return err
		}
	}
	if p.RecordsOnly {
		return nil
	}
	return s.createPieces(ctx, p)
}

func (s *store) createPieces(ctx context.Context, p *vectors.Place) error {
	index := pieces(p)
	if p.Dims > s.kind.Dims {
		return connect.Fatal(fmt.Errorf("%s keeps embeddings with at most %d dimensions", s.kind.Title, s.kind.Dims))
	}
	have, err := s.mapping(ctx, index)
	if err != nil {
		return err
	}
	if have == nil {
		words := object{"type": "text"}
		if len(s.cfg.Forms) > 0 { // the text once more, in the forms of each language
			more := object{}
			for _, l := range s.cfg.Forms {
				more[l] = object{"type": "text", "analyzer": l}
			}
			words["fields"] = more
		}
		err := s.create(ctx, index, s.kind.Settings(s.major, s.minor), object{
			vectors.FieldDoc:     object{"type": "keyword"},
			vectors.FieldNo:      object{"type": "integer"},
			vectors.FieldText:    words,
			vectors.FieldReaders: object{"type": "keyword"},
			vectors.FieldLimited: object{"type": "keyword"},
			vectors.FieldVector:  s.kind.Vector(p),
		})
		if err != nil {
			return err
		}
		if have, err = s.mapping(ctx, index); err != nil {
			return err
		}
	}
	dims, metric, ours := s.kind.Holds(have[vectors.FieldVector])
	if !ours {
		return connect.Fatal(fmt.Errorf("the index %s exists, but this product did not make it. Choose another name", index))
	}
	if dims != p.Dims || metric != s.kind.Metric[p.Metric] {
		return connect.Fatal(fmt.Errorf("the index %s holds %d dimensions with the distance %q, but the settings need %d and %q",
			index, dims, metric, p.Dims, s.kind.Metric[p.Metric]))
	}
	add, used := object{}, map[string]string{}
	for _, c := range p.Columns {
		at := fieldName(c.Name)
		if other, twice := used[at]; twice || at == "" {
			return connect.Fatal(fmt.Errorf("the columns %q and %q would get the same field in %s. Leave one out with \"columns to keep\"", other, c.Name, s.kind.Title))
		}
		used[at] = c.Name
		want := fieldType(c.Type)
		if got, there := have[at]; !there {
			add[at] = want
		} else if got.Type != want["type"] && !(got.Type == "" && want["type"] == "object") {
			return connect.Fatal(fmt.Errorf("the field %s of the index %s is %s, but the source now sends %s. %s cannot change it: copy to a new index", at, index, got.Type, want["type"], s.kind.Title))
		}
	}
	if len(add) == 0 {
		return nil
	}
	return s.admin(ctx, http.MethodPut, "/"+index+"/_mapping", nil, object{"properties": add}, nil)
}

// fieldName replaces dots, which would make a nested field.
func fieldName(column string) string {
	return strings.TrimSpace(strings.ReplaceAll(column, ".", "_"))
}

// fieldType keeps values that do not fit in the document, but not in the index, so that one odd
// value does not stop a whole document.
func fieldType(kind string) object {
	switch kind {
	case connect.Boolean:
		return object{"type": "boolean"}
	case connect.Int, connect.Long:
		return object{"type": "long", "ignore_malformed": true}
	case connect.Float, connect.Double, connect.Decimal:
		return object{"type": "double", "ignore_malformed": true}
	case connect.Date, connect.Timestamp, connect.Timestamptz:
		return object{"type": "date", "format": "strict_date_optional_time_nanos", "ignore_malformed": true}
	case connect.Struct, connect.List:
		return object{"type": "object", "enabled": false}
	}
	return object{"type": "keyword", "ignore_above": 8000} // 32766 bytes is the limit of one term
}
