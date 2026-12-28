package vectors

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
)

// Dest is a connect.Destination and connect.Eraser on top of any Store.
type Dest struct {
	store  Store
	embed  *Embedder
	cfg    Config
	tables map[string]*table
	rights *Place // the table with the rights, once it is known
	log    *slog.Logger
}

var (
	_ connect.Destination = (*Dest)(nil)
	_ connect.Eraser      = (*Dest)(nil)
)

// table is one table of the connection, with the columns that matter found.
type table struct {
	t      *connect.Target
	place  *Place
	keys   []string // names of the key columns
	text   []int
	keep   []int
	rights int            // column with the rights, or -1
	grants *grants        // set for a table with rights,
	access *accessColumns // or this one
	people *personColumns // set for the table that says who belongs to which group
	mark   string         // Target.Mark of the batch
}

func (tb *table) isRights() bool { return tb.grants != nil || tb.access != nil }

// Opener connects a store with the settings that only it has.
type Opener func(ctx context.Context, s connect.Settings, c Config) (Store, error)

var stores = map[string]Opener{}

// Register makes a store known to the connect service and to the search.
func Register(kind string, open Opener) {
	stores[kind] = open
	connect.RegisterDestination(kind, func(ctx context.Context, s connect.Settings) (connect.Destination, error) {
		return Open(ctx, kind, s)
	})
}

// Open connects a registered store for writing.
func Open(ctx context.Context, kind string, s connect.Settings) (connect.Destination, error) {
	return New(ctx, s, stores[kind])
}

// New connects a store with the settings that all vector stores share, and the second copy when
// there is one. With an error it returns a true nil: the base closes whatever is not nil.
func New(ctx context.Context, s connect.Settings, open Opener) (connect.Destination, error) {
	now, err := newDest(ctx, s, open)
	if err != nil {
		return nil, err
	}
	other := second(s)
	if other == nil {
		return now, nil
	}
	next, err := newDest(ctx, other, open)
	if err == nil && next.cfg.Copy == now.cfg.Copy {
		err = connect.Fatal(errors.New("the two copies need different names"))
	}
	if err != nil {
		_ = now.Close()
		return nil, fmt.Errorf("the second copy: %w", err)
	}
	return &Both{now: now, next: next}, nil
}

func newDest(ctx context.Context, s connect.Settings, open Opener) (*Dest, error) {
	cfg, err := readConfig(s)
	if err != nil {
		return nil, err
	}
	embed, err := newEmbedder(s, cfg)
	if err != nil {
		return nil, err
	}
	store, err := open(ctx, s, cfg)
	if err != nil {
		return nil, err
	}
	return &Dest{store: store, embed: embed, cfg: cfg, tables: map[string]*table{}, log: slog.Default()}, nil
}

func (d *Dest) Close() error {
	d.embed.api.Close()
	return d.store.Close()
}

func (d *Dest) Check(ctx context.Context) error {
	if err := d.embed.Probe(ctx); err != nil {
		return err
	}
	return d.store.Check(ctx)
}

func ref(t *connect.Target) string { return strings.ToLower(t.Schema + "." + t.Name) }

// understand finds out what a table is for. It asks nobody.
func (d *Dest) understand(t *connect.Target) (*table, error) {
	tb := &table{t: t, keys: t.Keys, rights: -1, place: d.docs(where{t.Schema, t.Name})}
	tb.place.Filter = d.cfg.Filter
	fail := func(text string, a ...any) (*table, error) {
		return nil, connect.Fatal(fmt.Errorf(ref(t)+": "+text, a...))
	}
	if d.cfg.Rights == RightsAccess && is(t, d.cfg.RightsTable) {
		a, err := understandAccess(t)
		if err != nil {
			return fail("%w", err)
		}
		tb.access, tb.place = a, d.rightsPlace(t.Schema)
		return tb, nil
	}
	if d.cfg.Rights == RightsAccess && is(t, d.cfg.Principals) {
		a, err := understandPeople(t)
		if err != nil {
			return fail("%w", err)
		}
		tb.people, tb.place = a, d.recordsPlace(d.cfg.Principals, t.Schema)
		return tb, nil
	}
	if d.cfg.Rights == RightsTable && is(t, d.cfg.RightsTable) {
		if is(t, d.cfg.Documents) {
			return fail("the rights and the documents must be two tables")
		}
		g, err := d.understandGrants(t)
		if err != nil {
			return fail("%w", err)
		}
		tb.grants, tb.place = g, d.rightsPlace(t.Schema)
		return tb, nil
	}
	names, named := d.cfg.Text.of(t)
	found, missing := part(t, names)
	if named && len(missing) > 0 {
		return fail("it has no column %s to take text from", strings.Join(missing, ", "))
	}
	if len(found) == 0 {
		return fail("%w", errNoText)
	}
	tb.text = found
	keep, _ := d.cfg.Keep.of(t)
	wanted, _ := part(t, keep)
	for i, c := range t.Columns {
		if slices.Contains([]string{FieldDoc, FieldNo, FieldText, FieldReaders, FieldLimited, FieldVector}, strings.ToLower(c.Name)) {
			return fail("its column %s has a name that is needed for the pieces", c.Name)
		}
		if c.Type == connect.Binary {
			continue
		}
		if slices.Contains(wanted, i) || c.Name == connect.Misfits || len(keep) == 0 && !slices.Contains(found, i) {
			tb.keep = append(tb.keep, i)
			tb.place.Columns = append(tb.place.Columns, c)
		}
	}
	if d.cfg.Rights == RightsAccess && len(t.Keys) != 1 {
		return fail("its key has %d columns, but the table %s can name a document only by one", len(t.Keys), d.cfg.RightsTable)
	}
	if d.cfg.Rights == RightsColumn {
		if tb.rights = column(t, d.cfg.RightsColumn); tb.rights < 0 {
			return fail("it has no column %s with the rights", d.cfg.RightsColumn)
		}
	}
	return tb, nil
}

// prepared is understand, plus making sure that the places exist.
func (d *Dest) prepared(ctx context.Context, t *connect.Target) (*table, error) {
	tb, err := d.understand(t)
	if err != nil {
		return nil, err
	}
	if tb.people != nil {
		if err := d.store.Create(ctx, tb.place); err != nil {
			return nil, err
		}
		d.tables[ref(t)] = tb
		return tb, nil
	}
	if !tb.isRights() {
		if err := d.store.Create(ctx, tb.place); err != nil {
			return nil, err
		}
	}
	if tb.isRights() || d.governed(t) {
		rights := d.rightsPlace(t.Schema)
		if d.rights != nil && d.rights.Name() != rights.Name() {
			return nil, connect.Fatal(fmt.Errorf("the table %s with the rights is in another schema than the documents. Name it with its schema", d.cfg.RightsTable))
		}
		if d.rights == nil {
			// The rights may arrive later, or never. Until then nobody sees the documents.
			if err := d.store.Create(ctx, rights); err != nil {
				return nil, err
			}
			if d.cfg.Rights == RightsAccess { // so that the search finds nobody, and not an error
				if err := d.store.Create(ctx, d.recordsPlace(d.cfg.Principals, t.Schema)); err != nil {
					return nil, err
				}
			}
			d.rights = rights
		}
	}
	if !tb.isRights() {
		if err := d.mark(ctx, tb); err != nil {
			return nil, err
		}
	}
	d.tables[ref(t)] = tb
	return tb, nil
}

// rightsPlace is where the rights are kept. Its name comes from the settings alone, so that the
// documents find it also before the first right arrives.
func (d *Dest) rightsPlace(schema string) *Place { return d.recordsPlace(d.cfg.RightsTable, schema) }

// recordsPlace is for a table that has no pieces.
func (d *Dest) recordsPlace(name, schema string) *Place {
	if s, n, both := strings.Cut(name, "."); both {
		schema, name = s, n
	}
	return &Place{Schema: strings.ToLower(schema), Table: d.named(strings.ToLower(name)), Dims: d.cfg.Dims, Metric: d.cfg.Metric, RecordsOnly: true}
}

// governed tells whether the table with the rights is about this table with documents.
func (d *Dest) governed(t *connect.Target) bool {
	return d.cfg.Rights == RightsAccess || d.cfg.Rights == RightsTable && is(t, d.cfg.Documents)
}

// note says which model a place is for.
type note struct {
	Model  string `json:"model,omitempty"`
	Dims   int    `json:"dims,omitempty"`
	Metric string `json:"metric,omitempty"`
	Forms  string `json:"forms,omitempty"` // languages of the word forms
	Cut    string `json:"cut,omitempty"`   // size of the pieces and what two of them share
}

func (d *Dest) note() note {
	return note{Model: d.cfg.Model, Dims: d.cfg.Dims, Metric: d.cfg.Metric, Forms: strings.Join(d.cfg.Forms, " "), Cut: fmt.Sprintf("%d/%d", d.cfg.Size, d.cfg.Lap)}
}

var noteID = id("note", "model")

func (d *Dest) readNote(ctx context.Context, p *Place) (n note, found bool, err error) {
	recs, err := d.store.Records(ctx, p, []string{noteID})
	if err != nil || len(recs) == 0 {
		return n, false, err
	}
	return n, true, json.Unmarshal([]byte(recs[0].Body), &n)
}

// Prepare checks the model before anything is written: embeddings of two models must never mix.
func (d *Dest) Prepare(ctx context.Context, t *connect.Target) error {
	if tb, err := d.understand(t); err != nil {
		return err
	} else if !tb.isRights() && tb.people == nil {
		if err := d.embed.Probe(ctx); err != nil {
			return err
		}
	}
	_, err := d.prepared(ctx, t)
	return err
}

// mark notes which model the place is for, or refuses another one.
func (d *Dest) mark(ctx context.Context, tb *table) error {
	want := d.note()
	got, found, err := d.readNote(ctx, tb.place)
	if err != nil {
		return err
	}
	if found && got.Cut == "" { // written by a version that did not note it
		got.Cut, found = want.Cut, got.Model != want.Model || got.Dims != want.Dims || got.Metric != want.Metric || got.Forms != want.Forms
	}
	if found && got != want {
		if want.Forms, want.Cut = got.Forms, got.Cut; got == want {
			return connect.Fatal(fmt.Errorf("%s was filled with other word forms or another size of the pieces. Put the old setting back, and change it under AI search, on the page of this store: "+
				"it fills a second copy beside this one, and compares the two", ref(tb.t)))
		}
		return connect.Fatal(fmt.Errorf("%s holds embeddings of the model %s with %d dimensions and the distance %s. Copy to a new table, or remove the old one first",
			ref(tb.t), got.Model, got.Dims, got.Metric))
	}
	if !found {
		raw, _ := json.Marshal(want)
		if err := d.store.PutRecords(ctx, tb.place, []Record{{ID: noteID, Body: string(raw)}}); err != nil {
			return err
		}
	}
	if err := d.describe(ctx, tb); err != nil {
		return err
	}
	if d.governed(tb.t) {
		return d.addPlace(ctx, where{tb.t.Schema, tb.t.Name})
	}
	return nil
}

func (d *Dest) table(ctx context.Context, t *connect.Target) (*table, error) {
	if tb := d.tables[ref(t)]; tb != nil && len(tb.t.Columns) == len(t.Columns) {
		return tb, nil
	}
	return d.prepared(ctx, t)
}

func (d *Dest) Apply(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	refused, err := d.apply(ctx, t, rows)
	if err != nil {
		return err
	}
	return refusal(refused)
}

func refusal(refused error) error {
	if refused != nil {
		// All other rows are written. The base sends them again while it looks for the bad one;
		// they did not change, so that costs nothing.
		return connect.BadRow(refused)
	}
	return nil
}

// apply says apart what the content of some rows caused (refused) and what stopped the work (err).
func (d *Dest) apply(ctx context.Context, t *connect.Target, rows []connect.Row) (refused, err error) {
	tb, err := d.table(ctx, t)
	if err != nil {
		return nil, err
	}
	tb.mark = t.Mark
	switch {
	case tb.access != nil:
		return d.applyAccess(ctx, tb, rows)
	case tb.grants != nil:
		return d.applyGrants(ctx, tb, rows)
	case tb.people != nil:
		return d.applyPeople(ctx, tb, rows)
	}
	return d.applyDocs(ctx, tb, rows)
}

func (d *Dest) Truncate(ctx context.Context, t *connect.Target) error {
	tb, err := d.table(ctx, t)
	if err != nil {
		return err
	}
	if tb.isRights() {
		return d.forgetRights(ctx, tb.place)
	}
	if err := d.store.Empty(ctx, tb.place); err != nil || tb.people != nil {
		return err
	}
	return d.mark(ctx, tb)
}

func hash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

func texts(key []any) []string {
	out := make([]string, len(key))
	for i, v := range key {
		out[i] = text(v)
	}
	return out
}
