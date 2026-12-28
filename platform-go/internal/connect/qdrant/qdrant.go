// Package qdrant keeps pieces of text with their embeddings in Qdrant.
package qdrant

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func init() { vectors.Register("qdrant", openStore) }

const (
	mostName  = 200      // Qdrant makes a folder with this name
	mostBytes = 16 << 20 // half of what the server takes by default
	page      = 500
)

type store struct {
	api   *vectors.API
	mu    sync.Mutex
	cfg   vectors.Config
	words map[string]bool // whether a collection can be searched by words
}

type object = map[string]any

// Connect returns the client for a login.
func Connect(s connect.Settings) (*vectors.API, error) {
	if err := s.Need("url"); err != nil {
		return nil, err
	}
	tlsConfig, err := vectors.TLS(s.Str("ca_certificate"), s.Bool("verify_tls", true))
	if err != nil {
		return nil, err
	}
	head := http.Header{}
	if key := s.Str("api_key"); key != "" {
		head.Set("api-key", key)
	}
	return vectors.NewAPI("Qdrant", s.Str("url"), s.Bool("allow_http", false), head, tlsConfig)
}

func openStore(_ context.Context, s connect.Settings, c vectors.Config) (vectors.Store, error) {
	api, err := Connect(s)
	if err != nil {
		return nil, err
	}
	return &store{api: api, cfg: c, words: map[string]bool{}}, nil
}

func (s *store) Close() error { s.api.Close(); return nil }

// name makes a collection name. Characters that cannot be in a folder name are replaced, and a
// hash keeps two such names apart.
func name(full string) string {
	return vectors.Safe(full, strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, full), mostName)
}

func path(full, rest string) string { return "/collections/" + url.PathEscape(name(full)) + rest }

func pieces(p *vectors.Place) string  { return p.Name() }
func records(p *vectors.Place) string { return vectors.RecordsOf(p.Name()) }

// admin is for calls without rows; their errors may be shown in full.
func (s *store) admin(ctx context.Context, method, at string, in, out any) error {
	_, err := s.api.Do(ctx, method, at, nil, in, out)
	return vectors.Explain(err)
}

func (s *store) Check(ctx context.Context) error {
	var out struct {
		Result struct {
			Collections []struct{} `json:"collections"`
		} `json:"result"`
	}
	return s.admin(ctx, http.MethodGet, "/collections", nil, &out)
}

func (s *store) exists(ctx context.Context, full string) (bool, error) {
	var out struct {
		Result struct {
			Exists bool `json:"exists"`
		} `json:"result"`
	}
	err := s.admin(ctx, http.MethodGet, path(full, "/exists"), nil, &out)
	return out.Result.Exists, err
}

func (s *store) index(ctx context.Context, full, field, kind string) error {
	_, err := s.api.Do(ctx, http.MethodPut, path(full, "/index"), url.Values{"wait": {"true"}}, object{"field_name": field, "field_schema": kind}, nil)
	return vectors.Explain(err)
}

// distance is how Qdrant calls it. It normalizes vectors by itself for Cosine.
func distance(metric string) string {
	return map[string]string{"cosine": "Cosine", "dot": "Dot", "l2": "Euclid"}[metric]
}

func (s *store) Create(ctx context.Context, p *vectors.Place) error {
	if err := s.create(ctx, records(p), object{}, ""); err != nil {
		return err
	}
	if err := s.index(ctx, records(p), vectors.FieldFind, "keyword"); err != nil || p.RecordsOnly {
		return err
	}
	if err := s.create(ctx, pieces(p), object{"size": p.Dims, "distance": distance(p.Metric)}, wordVector); err != nil {
		return err
	}
	info, err := s.look(ctx, p)
	if err != nil {
		return err
	}
	if v := info.Vectors; v.Size != p.Dims || v.Distance != distance(p.Metric) {
		return connect.Fatal(fmt.Errorf("the collection %s holds %d dimensions with the distance %q, but the settings need %d and %q",
			name(pieces(p)), v.Size, v.Distance, p.Dims, distance(p.Metric)))
	}
	for field, kind := range map[string]string{vectors.FieldDoc: "uuid", vectors.FieldNo: "integer", vectors.FieldReaders: "keyword", vectors.FieldLimited: "keyword"} {
		if err := s.index(ctx, pieces(p), field, kind); err != nil {
			return err
		}
	}
	for _, c := range p.Columns {
		if slices.ContainsFunc(p.Filter, func(f string) bool { return strings.EqualFold(f, c.Name) }) {
			if err := s.index(ctx, pieces(p), key(c.Name), indexKind(c.Type)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *store) create(ctx context.Context, full string, config object, sparse string) error {
	there, err := s.exists(ctx, full)
	if err != nil || there {
		return err
	}
	in := object{"vectors": config}
	if sparse != "" {
		in["sparse_vectors"] = object{sparse: object{"modifier": "idf"}}
	}
	err = s.admin(ctx, http.MethodPut, path(full, ""), in, nil)
	if vectors.Status(err) == http.StatusConflict { // a try before this one made it
		return nil
	}
	return err
}

var plain = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// key writes a column name for filters, where a dot would mean a nested field.
func key(column string) string {
	if plain.MatchString(column) {
		return column
	}
	return `"` + strings.ReplaceAll(column, `"`, `\"`) + `"`
}

func indexKind(kind string) string {
	switch kind {
	case connect.Boolean:
		return "bool"
	case connect.Int, connect.Long:
		return "integer"
	case connect.Float, connect.Double, connect.Decimal:
		return "float"
	case connect.Date, connect.Timestamp, connect.Timestamptz:
		return "datetime"
	}
	return "keyword"
}
