package vectors

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
)

// Who is what one caller may be compared with. A caller may see a piece when an entry of Readers
// is in its first list and an entry of Limited in its second.
type Who struct{ Readers, Limited []string }

func (w Who) sees(a Access) bool {
	in := func(have, want []string) bool {
		return slices.ContainsFunc(have, func(h string) bool { return slices.Contains(want, h) })
	}
	return in(a.Readers, w.Readers) && in(a.Limited, w.Limited)
}

func all(who []Who, a Access) bool {
	return len(who) > 0 && !slices.ContainsFunc(who, func(w Who) bool { return !w.sees(a) })
}

// Equal is a condition on a column that is kept next to the text.
type Equal struct {
	Column connect.Column
	Value  any
}

// Query asks for the pieces nearest to Vector, or when Words is set, for those with these words.
type Query struct {
	Vector []float32 // always set; a search for words does not have to use it
	Words  string
	Who    []Who // every one of them must be allowed. Never empty, and no list in it is empty.
	Where  []Equal
	Limit  int
}

// Hit is a piece that was found.
type Hit struct {
	Doc     string
	Item    string // the key of the document, for documents of an app source
	No      int
	Text    string
	Access  Access
	Columns map[string]any
	Score   float64 // of the store for one kind of search, of merge for both; larger is better
}

// Condition checks a condition that a caller wrote and gives it the type of its column.
func (r *Reader) Condition(name string, value any) (Equal, error) {
	at := slices.IndexFunc(r.place.Columns, func(c connect.Column) bool { return c.Name == name })
	if at < 0 || !slices.ContainsFunc(r.d.cfg.Filter, func(f string) bool { return strings.EqualFold(f, name) }) {
		return Equal{}, fmt.Errorf("the column %s is not one of the columns to filter by", clip(name, 100))
	}
	c := r.place.Columns[at]
	wrong := func(want string) (Equal, error) {
		return Equal{}, fmt.Errorf("the condition on %s must be %s", name, want)
	}
	switch c.Type {
	case connect.Boolean:
		if _, ok := value.(bool); !ok {
			return wrong("true or false")
		}
	case connect.Int, connect.Long:
		n, _ := value.(json.Number)
		whole, err := n.Int64()
		if err != nil {
			return wrong("a whole number")
		}
		value = whole
	case connect.Float, connect.Double, connect.Decimal:
		n, _ := value.(json.Number)
		number, err := n.Float64()
		if err != nil {
			return wrong("a number")
		}
		value = number
	case connect.String:
		if _, ok := value.(string); !ok {
			return wrong("a text")
		}
	default: // the stores compare dates in different ways, and nested values not at all
		return Equal{}, fmt.Errorf("the column %s has the type %s. Conditions are possible on texts, numbers, and columns with yes or no", name, c.Type)
	}
	return Equal{Column: c, Value: value}, nil
}

// Key is the key of the document that a piece belongs to, or "" when it is not kept next to it.
func (r *Reader) Key(h Hit) string {
	parts := make([]string, len(r.about.Keys))
	for i, k := range r.about.Keys {
		if parts[i] = text(h.Columns[k]); parts[i] == "" {
			return h.Item
		}
	}
	return strings.Join(parts, ",")
}

const nearRank = 60 // the usual constant of reciprocal rank fusion: how little the first places count

// merge joins results by rank, because the scores of two kinds of search cannot be compared.
func merge(lists ...[]Hit) []Hit {
	type key struct {
		doc string
		no  int
	}
	at, out := map[key]int{}, []Hit{}
	for _, list := range lists {
		for rank, h := range list {
			k := key{h.Doc, h.No}
			i, seen := at[k]
			if !seen {
				i, at[k] = len(out), len(out)
				h.Score = 0
				out = append(out, h)
			}
			out[i].Score += 1 / float64(nearRank+rank+1)
		}
	}
	slices.SortStableFunc(out, func(a, b Hit) int { return cmp.Compare(b.Score, a.Score) })
	return out
}

// FromFields makes a hit from the fields of a document store.
func FromFields(fields map[string]any, field func(connect.Column) string, p *Place, score float64) Hit {
	h := Hit{Score: score, Columns: map[string]any{}}
	h.Doc, _ = fields[FieldDoc].(string)
	h.Text, _ = fields[FieldText].(string)
	if no, ok := fields[FieldNo].(float64); ok {
		h.No = int(no)
	}
	h.Access = Access{Readers: names(fields[FieldReaders]), Limited: names(fields[FieldLimited])}
	for _, c := range p.Columns {
		if v, there := fields[field(c)]; there && v != nil {
			h.Columns[c.Name] = v
		}
	}
	return h
}

func names(v any) []string {
	out := []string{}
	list, _ := v.([]any)
	for _, n := range list {
		if s, ok := n.(string); ok {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}
