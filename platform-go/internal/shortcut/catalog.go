package shortcut

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Tables are the tables of one query as the catalog has them now.
type Tables []Table

type Table struct {
	Name    string
	Version string   // the address of its metadata file: every change of a table writes a new one
	Zoned   bool     // has a column with times in a zone
	Careful []string // columns of other types than those in plainTypes
}

func (t Tables) versions() string {
	var parts []string
	for _, v := range t {
		parts = append(parts, v.Name+"\x01"+v.Version)
	}
	slices.Sort(parts)
	return strings.Join(parts, "\x02")
}

func (t Tables) zoned() bool { return slices.ContainsFunc(t, func(v Table) bool { return v.Zoned }) }

func (t Tables) careful() []string {
	out := []string{}
	for _, v := range t {
		out = append(out, v.Careful...)
	}
	return out
}

// plainTypes compare in the same way on Trino and DuckDB. Of double that is not so: see NaN.
var plainTypes = map[string]bool{"boolean": true, "int": true, "long": true, "decimal": true, "date": true, "timestamp": true,
	"timestamptz": true, "string": true}

type field struct {
	Name    string          `json:"name"`
	Type    json.RawMessage `json:"type"`
	Fields  []field         `json:"fields"`
	Element json.RawMessage `json:"element"`
	Key     json.RawMessage `json:"key"`
	Value   json.RawMessage `json:"value"`
}

// look adds what a field holds, with everything nested in it.
func (t *Table) look(f field) {
	var plain string
	if json.Unmarshal(f.Type, &plain) == nil {
		t.Zoned = t.Zoned || plain == "timestamptz"
		if kind, _, _ := strings.Cut(plain, "("); !plainTypes[kind] {
			t.Careful = append(t.Careful, f.Name)
		}
		return
	}
	t.Careful = append(t.Careful, f.Name)
	var inner field
	if len(f.Type) == 0 || json.Unmarshal(f.Type, &inner) != nil {
		return
	}
	for _, v := range inner.Fields {
		t.look(v)
	}
	for _, v := range []json.RawMessage{inner.Element, inner.Key, inner.Value} {
		if len(v) > 0 {
			t.look(field{Name: f.Name, Type: v})
		}
	}
}

type Catalog interface {
	// Look fails when one of them is no table of the lake, such as a view.
	Look(ctx context.Context, names []string) (Tables, error)
}

// REST asks the Iceberg REST catalog that Trino and DuckDB use too.
type REST struct {
	URI, Warehouse string
	HTTP           *http.Client

	mu     sync.Mutex
	prefix *string
}

const catalogTime = 2 * time.Second

func (c *REST) Look(ctx context.Context, names []string) (Tables, error) {
	ctx, end := context.WithTimeout(ctx, catalogTime)
	defer end()
	if len(names) == 0 { // only a question whether it answers
		c.mu.Lock()
		c.prefix = nil
		c.mu.Unlock()
	}
	prefix, err := c.where(ctx)
	if err != nil {
		return nil, err
	}
	out, errs := make(Tables, len(names)), make([]error, len(names))
	var all sync.WaitGroup
	for i, name := range names {
		all.Go(func() { out[i], errs[i] = c.table(ctx, prefix, name) })
	}
	all.Wait()
	return out, errors.Join(errs...)
}

// where asks once which part of the catalog holds the warehouse.
func (c *REST) where(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prefix != nil {
		return *c.prefix, nil
	}
	var conf struct{ Defaults, Overrides map[string]string }
	if err := c.get(ctx, "/v1/config?warehouse="+url.QueryEscape(c.Warehouse), &conf); err != nil {
		return "", err
	}
	prefix := cmpOr(conf.Overrides["prefix"], conf.Defaults["prefix"])
	if prefix != "" {
		if plain, err := url.PathUnescape(prefix); err == nil { // some catalogs give it escaped
			prefix = plain
		}
		prefix = "/" + url.PathEscape(prefix)
	}
	c.prefix = &prefix
	return prefix, nil
}

func (c *REST) table(ctx context.Context, prefix, name string) (Table, error) {
	schema, table, ok := strings.Cut(name, ".")
	if !ok || strings.Contains(table, ".") {
		return Table{}, fmt.Errorf("%s is not written as schema.table", name)
	}
	var got struct {
		Location string `json:"metadata-location"`
		Metadata struct {
			Current int `json:"current-schema-id"`
			Schemas []struct {
				ID     int     `json:"schema-id"`
				Fields []field `json:"fields"`
			} `json:"schemas"`
		} `json:"metadata"`
	}
	at := "/v1" + prefix + "/namespaces/" + url.PathEscape(schema) + "/tables/" + url.PathEscape(table)
	if err := c.get(ctx, at, &got); err != nil {
		return Table{}, err
	}
	if got.Location == "" {
		return Table{}, fmt.Errorf("%s has no version", name)
	}
	out := Table{Name: name, Version: got.Location}
	for _, s := range got.Metadata.Schemas {
		if s.ID == got.Metadata.Current {
			for _, f := range s.Fields {
				out.look(f)
			}
			return out, nil
		}
	}
	return Table{}, fmt.Errorf("the columns of %s are not known", name)
}

func (c *REST) get(ctx context.Context, path string, into any) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.URI, "/")+path, nil)
	if err != nil {
		return err
	}
	res, err := c.HTTP.Do(r)
	if err != nil {
		return errors.New("the lake catalog does not answer")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the lake catalog answered %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(into)
}
