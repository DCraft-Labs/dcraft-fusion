// Package webhook receives signed events over HTTP. It listens on a port of its own, given by
// CONNECT_WEBHOOK_LISTEN, and answers only after an event is stored.
package webhook

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/contract"
)

const (
	schema = "webhook"
	table  = "events"
	batch  = 4000 // rows that are stored together, and events that may wait
)

func init() { connect.RegisterSource("webhook", open) }

var (
	endpointName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,63}$`)
	headerName   = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	schemes      = []string{standard, github, stripe, slack, shopify, generic}
)

type source struct{ e *endpoint }

// endpoint is one address that receives events.
type endpoint struct {
	path                 string // "<address>/<name>". The control plane gives every source an address of its own
	short                string // the name alone, for a source from before there were addresses
	customer             string
	name, scheme, header string
	secrets              [][]byte
	limit                int64
	split                bool // a list in a body becomes a row for each entry
	queue                chan *event
	gone                 chan struct{} // closed when nobody stores events any more
}

type event struct {
	rows []map[string]any
	done chan error
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	g, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return g, nil
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("endpoint", "scheme", "secret"); err != nil {
		return nil, err
	}
	e := &endpoint{name: s.Str("endpoint"), scheme: s.Str("scheme"), header: s.Str("signature_header"),
		limit: int64(appkit.Between(s.Int("max_kb", 1024), 1, 3072)) << 10, split: s.Bool("split_lists", false)}
	if !endpointName.MatchString(e.name) {
		return nil, connect.Fatal(errors.New("the name of the endpoint must have 3 to 64 small letters, digits or -"))
	}
	if address := s.Str("address"); address != "" {
		e.path, e.customer = address+"/"+e.name, s.Str("customer")
		if s.Bool("short_address", false) {
			e.short = e.name
		}
	}
	if !slices.Contains(schemes, e.scheme) {
		return nil, connect.Fatal(errors.New("this way of signing is not known"))
	}
	if e.scheme == generic && !headerName.MatchString(e.header) {
		return nil, connect.Fatal(errors.New("enter the name of the header that holds the signature"))
	}
	for _, text := range []string{s.Str("secret"), s.Str("previous_secret")} {
		if text == "" {
			continue
		}
		key, err := secretBytes(e.scheme, text)
		if err != nil {
			return nil, connect.Fatal(err)
		}
		e.secrets = append(e.secrets, key)
	}
	return &source{e: e}, nil
}

func (e *endpoint) paths() []string {
	if e.short == "" {
		return []string{e.path}
	}
	return []string{e.path, e.short}
}

func (g *source) Close() error                { return nil }
func (g *source) Check(context.Context) error { return nil } // nothing to reach: the settings were checked

func layout() connect.Table {
	return connect.Table{Schema: schema, Name: table, Keys: []string{"event_id"}, Columns: []connect.Column{
		{Name: "event_id", Type: connect.String}, {Name: "received_at", Type: connect.Timestamptz},
		{Name: "event_type", Type: connect.String, Nullable: true}, {Name: "content_type", Type: connect.String, Nullable: true},
		{Name: "body", Type: connect.String}, {Name: "body_encoding", Type: connect.String}}}
}

func (g *source) Discover(context.Context) ([]connect.Table, error) {
	return []connect.Table{layout()}, nil
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.read(ctx, f) }

func (g *source) read(ctx context.Context, f appkit.Feed) error {
	if g.e.path == "" { // a preview or a comparison. An event that these confirm would be lost
		return errors.New("a webhook has no rows to look at: its events come from the sender, and only a running connection may confirm them")
	}
	out, none := appkit.NewOut(f, schema), struct{}{}
	if err := listen(); err != nil {
		return err
	}
	if err := usable(f.Tables()); err != nil {
		return err
	}
	if err := f.Schema(ctx, layout()); err != nil {
		return err
	}
	if tables := out.Unloaded(); len(tables) > 0 { // there is nothing from before
		out.StartLoad(contract.Pos{})
		if err := out.Loaded(ctx, none, tables...); err != nil {
			return err
		}
	}
	g.e.queue, g.e.gone = make(chan *event, batch), make(chan struct{})
	if err := hooks.add(g.e); err != nil {
		return err
	}
	defer func() {
		hooks.remove(g.e)
		close(g.e.gone) // requests that wait are told to come again
	}()
	save := time.NewTicker(10 * time.Second)
	defer save.Stop()
	dirty := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-save.C:
			if !dirty {
				continue
			}
			if err := out.Save(ctx, none); err != nil {
				return err
			}
			dirty = false
		case first := <-g.e.queue:
			all, rows := []*event{first}, len(first.rows)
			for more := true; more && rows < batch; {
				select {
				case next := <-g.e.queue:
					all, rows = append(all, next), rows+len(next.rows)
				default:
					more = false
				}
			}
			out.Now()
			err := store(ctx, out, all)
			for _, e := range all {
				e.done <- err // has room
			}
			if hooks.stored(g.e.path, err == nil) > 1 {
				// Many senders come again only after an hour. Without this nobody would hear of it.
				return connect.Fatal(fmt.Errorf("events are refused because they cannot be stored: %w", err))
			}
			if err != nil {
				return err
			}
			dirty = true
		}
	}
}

// usable refuses key columns that an event can lack, before the first event is turned away for it.
func usable(tables []connect.Wanted) error {
	columns := layout().Columns
	for _, t := range tables {
		for _, k := range t.Keys {
			if !slices.ContainsFunc(columns, func(c connect.Column) bool { return c.Name == k && !c.Nullable }) {
				return connect.Fatal(fmt.Errorf("the key column %q is not filled in every event, so no event could be stored. Choose event_id in the connection", k))
			}
		}
	}
	return nil
}

func store(ctx context.Context, out *appkit.Out, all []*event) error {
	for _, e := range all {
		for _, row := range e.rows {
			if err := out.PutNew(ctx, table, row); err != nil {
				return err
			}
		}
	}
	return out.Flush(ctx)
}
