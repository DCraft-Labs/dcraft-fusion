package proof

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"

	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/worker"
)

// docsCopy is a table of documents in a vector store. The store has pieces of text with their
// embeddings, and for each document one record with hashes of the text. So documents are matched
// by the ID that the writer makes of the key, and compared by the version of their text.
type docsCopy struct {
	r     *vectors.Reader
	about vectors.About
	notes string
}

func openDocs(ctx context.Context, at *place) (copySide, error) {
	r, err := vectors.OpenReader(ctx, at.Kind, at.Settings, at.Schema, at.Table, false)
	if err != nil {
		if errors.Is(err, vectors.ErrNotReady) {
			err = worker.Permanent(err)
		}
		return nil, said(err)
	}
	about, known := r.About()
	if r.Rights() {
		err = worker.Permanent(errors.New("this table holds rights or people, not documents. The store keeps them in another form, so they cannot be compared with the source"))
	} else if !known {
		err = worker.Permanent(errors.New("the store does not say yet which columns its documents are made of. It does after the next change of the table"))
	}
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	c := &docsCopy{r: r, about: about}
	if vectors.SecondCopy(at.Settings) {
		c.notes = "Only the copy that the search uses was compared, not the second one for the next model."
	}
	return c, nil
}

func (c *docsCopy) named(column string) string    { return column }
func (c *docsCopy) label() string                 { return "the vector store" }
func (c *docsCopy) note() string                  { return c.notes }
func (c *docsCopy) refresh(context.Context) error { return nil }
func (c *docsCopy) position(*string) (mark, bool) { return mark{}, false }
func (c *docsCopy) version() string               { return "" }
func (c *docsCopy) close()                        { _ = c.r.Close() }

// fields are the columns that a document's ID and text are made of.
func (c *docsCopy) fields() (out fieldList, _ error) {
	for _, n := range append(slices.Clone(c.about.Keys), c.about.Text...) {
		if !slices.ContainsFunc(out, func(f field) bool { return f.Name == n }) {
			out = append(out, field{Name: n, Type: arrow.BinaryTypes.String, Nullable: true})
		}
	}
	return out, nil
}

// docs says how rows of the source become documents.
type docs struct {
	c        *docsCopy
	keys     []int // places in the plan's columns, in the order of the store
	text     []int
	versions bool // false: only whether a document is there
}

// wanted prepares the plan for comparing documents.
func (c *docsCopy) wanted(p *plan, src []sourceColumn) (*docs, error) {
	d := &docs{c: c, versions: src != nil}
	at := func(name string) int {
		return slices.IndexFunc(p.columns, func(o column) bool { return o.lake == name })
	}
	for _, k := range c.about.Keys {
		i := at(k)
		if i < 0 {
			return nil, worker.Permanent(fmt.Errorf("the key column %q cannot be compared, so documents cannot be matched", k))
		}
		if kind := p.columns[i].src.kind; src != nil && kind != kText && kind != kWhole && kind != kUUID && kind != kBytes {
			return nil, worker.Permanent(fmt.Errorf("the key column %q has the type %s. The store knows documents only by a hash of the key's text, and that text cannot be made again from this type", k, p.columns[i].src.typeName))
		}
		d.keys = append(d.keys, i)
	}
	for _, name := range c.about.Text {
		i := at(name)
		if i < 0 || src != nil && p.columns[i].src.kind != kText {
			d.versions = false
			continue
		}
		d.text = append(d.text, i)
	}
	return d, nil
}

func (d *docs) of(m *maker) (id, version string) {
	keys := make([]string, len(d.keys))
	for i, k := range d.keys {
		keys[i] = m.values[k]
	}
	id, version = d.c.r.DocID(keys...), "whole"
	if d.versions {
		texts := make([]string, len(d.text))
		for i, t := range d.text {
			texts[i] = m.values[t]
		}
		version = d.c.r.Version(texts)
	}
	return id, version
}

func (c *docsCopy) scan(ctx context.Context, p *plan, _ span, each func(record) error) error {
	var h hasher
	return c.r.Docs(ctx, func(d vectors.Doc) error {
		version := d.Version
		if !p.doc.versions {
			version = "whole"
		}
		if !d.Whole {
			version = "hidden"
		}
		h.value(version, false)
		return each(record{key: d.ID, sum: h.done()})
	})
}

func (c *docsCopy) find(ctx context.Context, p *plan, _ []string, each func(record) error) error {
	return c.scan(ctx, p, span{}, each)
}

// docSource gives the rows of a source as documents. A document's ID cannot be turned back into a
// key, so single documents are found by reading the table again.
type docSource struct {
	source
	pages func(ctx context.Context, each func([]record) error) error
}

func (s *docSource) ranged() bool { return false }

func (s *docSource) all(ctx context.Context, each func([]record) error) error {
	return s.pages(ctx, func(page []record) error {
		out := slices.Clone(page)
		for i := range out {
			out[i].key = out[i].doc
		}
		return each(out)
	})
}

func (s *docSource) byKeys(ctx context.Context, keys []string) (map[string]record, error) {
	return pick(ctx, s, keys)
}
