package vectors

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"dcraft/platform/internal/connect"
)

// Changing the model without a gap: while "change_model" is on, everything is written twice, to
// the copy that the search uses and to a second one with the settings "next_...". Loading the
// tables again fills the second copy; what did not change costs nothing in the first. Then the
// two change places, and later the old one is removed. Each copy has its own names in the
// store, and its own records and rights, so nothing of two models is ever in one place.

// perCopy are the settings that a copy has for itself. Nothing is taken from the other copy when
// one is missing: a key must not go to another server.
var perCopy = []string{"copy", "index", "embed_url", "embed_auth", "embed_api_key", "embed_model", "embed_dimensions",
	"embed_send_dimensions", "metric", "piece_size", "piece_overlap", "word_forms"}

// second returns the settings of the second copy, or nil when there is none.
func second(s connect.Settings) connect.Settings {
	if !s.Bool("change_model", false) {
		return nil
	}
	out := maps.Clone(s)
	maps.DeleteFunc(out, func(k string, _ any) bool { return strings.HasPrefix(k, "next_") })
	for _, k := range perCopy {
		delete(out, k)
		if v, ok := s["next_"+k]; ok {
			out[k] = v
		}
	}
	if out.Str("index") == "" { // of Pinecone; one index can hold both when they have the same shape
		out["index"] = s["index"]
	}
	out["change_model"] = false
	return out
}

// named is the name of a table in this copy.
func (d *Dest) named(table string) string {
	if d.cfg.Copy == "" {
		return table
	}
	return table + "__" + d.cfg.Copy
}

// Both writes two copies. A change counts as written when both have it.
type Both struct{ now, next *Dest }

var (
	_ connect.Destination = (*Both)(nil)
	_ connect.Eraser      = (*Both)(nil)
	_ connect.Lister      = (*Both)(nil)
	_ connect.Reloader    = (*Both)(nil)
)

// each runs one step on both copies. The one that is searched comes first.
func (b *Both) each(do func(*Dest) error) error {
	if err := do(b.now); err != nil {
		return err
	}
	if err := do(b.next); err != nil {
		return fmt.Errorf("the second copy: %w", err)
	}
	return nil
}

func (b *Both) Check(ctx context.Context) error {
	return b.each(func(d *Dest) error { return d.Check(ctx) })
}

func (b *Both) Prepare(ctx context.Context, t *connect.Target) error {
	return b.each(func(d *Dest) error { return d.Prepare(ctx, t) })
}

func (b *Both) Truncate(ctx context.Context, t *connect.Target) error {
	return b.each(func(d *Dest) error { return d.Truncate(ctx, t) })
}

func (b *Both) Close() error { return errors.Join(b.now.Close(), b.next.Close()) }

func (b *Both) Apply(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	var refused error
	err := b.each(func(d *Dest) error {
		no, err := d.apply(ctx, t, rows)
		refused = errors.Join(refused, no)
		return err
	})
	if err != nil { // trouble comes before bad rows: the base would set good rows aside
		return err
	}
	return refusal(refused)
}

// Erase counts the rows of the fuller copy; the second one may not have all of them yet.
func (b *Both) Erase(ctx context.Context, t *connect.Target, name string, values []string) (int64, error) {
	most := int64(0)
	err := b.each(func(d *Dest) error {
		n, err := d.Erase(ctx, t, name, values)
		most = max(most, n)
		return err
	})
	return most, err
}

func (b *Both) StartReload(ctx context.Context, t *connect.Target, id string) (mark string, err error) {
	err = b.each(func(d *Dest) (err error) { mark, err = d.StartReload(ctx, t, id); return err })
	return mark, err // both return the id itself
}

func (b *Both) EndReload(ctx context.Context, t *connect.Target, mark string, remove bool) (int64, error) {
	most := int64(0)
	err := b.each(func(d *Dest) error {
		n, err := d.EndReload(ctx, t, mark, remove)
		most = max(most, n)
		return err
	})
	return most, err
}
