package vectors

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"dcraft/platform/internal/connect"
)

// Outside is a collection that somebody else filled. It is only ever read. The fields are names
// in the entries; "metadata.source" is the field "source" inside of "metadata".
type Outside struct {
	Schema     string   `json:"schema"`     // of a table in PostgreSQL
	Collection string   `json:"collection"` // table, collection, index or namespace
	ID         string   `json:"id_field"`   // only for a table: the column with the ID of an entry
	Text       []string `json:"text_fields"`
	Rights     []string `json:"rights_fields"` // who may see an entry
	Document   string   `json:"document_field"`
}

// Entry is one entry of such a collection.
type Entry struct {
	ID     string
	Fields map[string]any
}

// Sample is a part of the entries.
type Sample struct {
	Entries []Entry
	Total   int64 // how many there are, as far as the store knows
	Random  bool  // false: the first ones in the order of the store
}

// Sampler reads at most this many entries.
type Sampler func(ctx context.Context, s connect.Settings, o Outside, most int) (*Sample, error)

var samplers = map[string]Sampler{}

func RegisterSampler(kind string, read Sampler) { samplers[kind] = read }

// ReadOutside reads entries of a store that is not ours.
func ReadOutside(ctx context.Context, kind string, s connect.Settings, o Outside, most int) (*Sample, error) {
	read, ok := samplers[kind]
	if !ok {
		return nil, connect.Fatal(fmt.Errorf("%s is not a vector store that can be read", clip(kind, 50)))
	}
	if o.Collection == "" && kind != "pinecone" { // there the empty name is a namespace of its own
		return nil, connect.Fatal(errors.New("the name of the collection is missing"))
	}
	return read(ctx, s, o, most)
}

// Names returns the fields that have to be read, without what is inside of them.
func (o Outside) Names() (out []string) {
	for _, f := range append(append([]string{o.ID, o.Document}, o.Text...), o.Rights...) {
		if f, _, _ = strings.Cut(f, "."); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// Get reads a field, also inside of others. A name with a dot in it is tried as it is first.
func (e Entry) Get(name string) any {
	in := e.Fields
	for {
		if v, ok := in[name]; ok {
			return v
		}
		first, rest, more := strings.Cut(name, ".")
		inner, ok := in[first].(map[string]any)
		if !more || !ok {
			return nil
		}
		in, name = inner, rest
	}
}

// Texts reads a value as texts: a list, or one text with commas.
func Texts(v any) (out []string) {
	switch v := v.(type) {
	case nil:
	case []any:
		for _, x := range v {
			if t := normal(x); t != "" {
				out = append(out, t)
			}
		}
	case string:
		for _, t := range strings.Split(v, ",") {
			if t = normal(t); t != "" {
				out = append(out, t)
			}
		}
	default:
		out = []string{normal(v)}
	}
	return out
}
