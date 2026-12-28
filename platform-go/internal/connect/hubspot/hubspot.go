// Package hubspot copies the CRM records of a HubSpot account.
//
// Signed in with the token of a service key or of a private app. First load: the list of a kind of
// record, then batch read for all its properties. Changes: the search, by the date of the last
// change. Deleted records are not announced: the IDs are listed again and compared.
// HubSpot does not say through these endpoints who may see a record, so no rights are sent.
package hubspot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const (
	schema = "hubspot"
	// The search learns of a change "a few moments" late.
	overlap = 5 * time.Minute
	// The search answers no more than this many results to one question.
	searchCap  = 10_000
	searchPage = 200
)

var (
	base    = "https://api.hubapi.com" // tests use their own
	plain   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,60}$`)
	objects = "contacts, companies, deals, tickets"
)

func init() { connect.RegisterSource("hubspot", open) }

type source struct {
	c, search *appkit.Client
	m         appkit.Mirror
	props     map[string][]string // object to its properties
	names     []string
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	if err := s.Need("access_token"); err != nil {
		return nil, err
	}
	names := appkit.Words(s.Str("objects"))
	if len(names) == 0 {
		names = appkit.Words(objects)
	}
	for _, n := range names {
		if !plain.MatchString(n) {
			return nil, connect.Fatal(fmt.Errorf("%q is not the name of a kind of record", n))
		}
	}
	token := s.Str("access_token")
	sign := func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
	// The smallest accounts allow 100 requests in 10 seconds, and the search 5 in one second.
	g := &source{c: appkit.NewClient("HubSpot", 8), search: appkit.NewClient("HubSpot search", 4), names: names, props: map[string][]string{}}
	g.c.Sign, g.search.Sign = sign, sign
	g.m = appkit.Mirror{Schema: schema,
		Poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 60), 30, 3600)) * time.Second,
		Compare: time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 168)) * time.Hour}
	return g, nil
}

func (g *source) Close() error { g.c.Close(); g.search.Close(); return nil }

func (g *source) Check(ctx context.Context) error {
	_, err := g.Discover(ctx)
	return err
}

func (g *source) Discover(ctx context.Context) ([]connect.Table, error) {
	if err := g.prepare(ctx); err != nil {
		return nil, appkit.Explain(err)
	}
	return g.m.Discover(ctx)
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.read(ctx, f) }

func (g *source) read(ctx context.Context, f appkit.Feed) error {
	if err := g.prepare(ctx); err != nil {
		return appkit.Explain(err)
	}
	return g.m.Read(ctx, f)
}

// prepare asks for the properties of every kind of record.
func (g *source) prepare(ctx context.Context) error {
	g.m.Kinds = nil
	for _, name := range g.names {
		var found struct {
			Results []struct{ Name string }
		}
		if err := g.c.Get(ctx, base+"/crm/v3/properties/"+name, &found); err != nil {
			return fmt.Errorf("the properties of %s: %w", name, err)
		}
		columns := map[string]string{"id": connect.String, "createdAt": connect.Timestamptz, "updatedAt": connect.Timestamptz}
		var props []string
		for _, p := range found.Results {
			if p.Name != "" && columns[p.Name] == "" {
				columns[p.Name] = connect.String // HubSpot writes every value as text
				props = append(props, p.Name)
			}
		}
		g.props[name] = props
		g.m.Kinds = append(g.m.Kinds, g.kind(name, columns))
	}
	return nil
}

type record struct {
	ID         string
	Properties map[string]any
	CreatedAt  string
	UpdatedAt  string
}

func (r record) row() map[string]any {
	row := map[string]any{}
	for name, v := range r.Properties {
		row[name] = v
	}
	row["id"] = r.ID
	if r.CreatedAt != "" {
		row["createdAt"] = r.CreatedAt
	}
	if r.UpdatedAt != "" {
		row["updatedAt"] = r.UpdatedAt
	}
	return row
}

type page struct {
	Results []record
	Paging  *struct {
		Next *struct{ After string }
	}
}

func (p page) after() string {
	if p.Paging == nil || p.Paging.Next == nil {
		return ""
	}
	return p.Paging.Next.After
}

// list walks the IDs of a kind of record.
func (g *source) list(ctx context.Context, object, after string, emit func(ids []string, next string) error) error {
	for {
		q := url.Values{"limit": {"100"}, "properties": {"hs_object_id"}}
		if after != "" {
			q.Set("after", after)
		}
		var p page
		if err := g.c.Get(ctx, base+"/crm/v3/objects/"+object+"?"+q.Encode(), &p); err != nil {
			return err
		}
		ids := make([]string, len(p.Results))
		for i, r := range p.Results {
			ids[i] = r.ID
		}
		after = p.after()
		if err := emit(ids, after); err != nil || after == "" {
			return err
		}
	}
}

// whole reads all properties of up to 100 records at once.
func (g *source) whole(ctx context.Context, object string, ids []string) ([]map[string]any, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	inputs := make([]map[string]string, len(ids))
	for i, id := range ids {
		inputs[i] = map[string]string{"id": id}
	}
	var p page
	_, err := g.c.JSON(ctx, http.MethodPost, base+"/crm/v3/objects/"+object+"/batch/read",
		map[string]any{"properties": g.props[object], "inputs": inputs}, &p)
	rows := make([]map[string]any, len(p.Results))
	for i, r := range p.Results {
		rows[i] = r.row()
	}
	return rows, err
}

func (g *source) kind(object string, columns map[string]string) *appkit.Kind {
	changed := "hs_lastmodifieddate"
	if object == "contacts" {
		changed = "lastmodifieddate"
	}
	return &appkit.Kind{Name: object, Keys: []string{"id"}, Columns: columns, Resume: true,
		Start: func(context.Context) (string, error) { return millis(g.c.Time().Add(-overlap)), nil },
		All: func(ctx context.Context, after string, emit func([]map[string]any, string) error) (string, error) {
			return "", g.list(ctx, object, after, func(ids []string, next string) error {
				rows, err := g.whole(ctx, object, ids)
				if err != nil {
					return err
				}
				return emit(rows, next)
			})
		},
		IDs: func(ctx context.Context, emit func([]uint64) error) error {
			return g.list(ctx, object, "", func(ids []string, _ string) error {
				numbers := make([]uint64, 0, len(ids))
				for _, id := range ids {
					n, err := strconv.ParseUint(id, 10, 64)
					if err != nil {
						return errors.New("HubSpot answered with an ID that is not a number")
					}
					numbers = append(numbers, n)
				}
				return emit(numbers)
			})
		},
		Changes: func(ctx context.Context, mark string, c appkit.Changes) (string, error) {
			next := millis(g.search.Time().Add(-overlap))
			return next, g.since(ctx, object, changed, mark, c)
		},
	}
}

func millis(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

type filter struct {
	Property string `json:"propertyName"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
}

// since gives every record that changed at or after the mark. The search stops at 10,000 results
// for one question, so the question moves along with the date, and along the IDs where more than
// that many records have the same date.
func (g *source) since(ctx context.Context, object, changed, mark string, c appkit.Changes) error {
	from, sameDate, lastID := mark, false, ""
	for {
		filters := []filter{{changed, "GTE", from}}
		order := changed
		if sameDate {
			filters, order = []filter{{changed, "EQ", from}, {"hs_object_id", "GT", lastID}}, "hs_object_id"
		}
		var after, seen string
		full := false
		for !full {
			ask := map[string]any{"filterGroups": []any{map[string]any{"filters": filters}}, "limit": searchPage,
				"sorts":      []any{map[string]string{"propertyName": order, "direction": "ASCENDING"}},
				"properties": g.props[object]}
			if after != "" {
				ask["after"] = after
			}
			var p page
			if _, err := g.search.JSON(ctx, http.MethodPost, base+"/crm/v3/objects/"+object+"/search", ask, &p); err != nil {
				return err
			}
			for _, r := range p.Results {
				if err := c.Put(r.row()); err != nil {
					return err
				}
				lastID = r.ID
				if at, ok := r.Properties[changed].(string); ok {
					if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
						seen = millis(t)
					}
				}
			}
			if after = p.after(); after == "" {
				break
			}
			n, _ := strconv.Atoi(after)
			full = n+searchPage > searchCap
		}
		switch {
		case sameDate && !full: // this date is done
			ms, err := strconv.ParseInt(from, 10, 64)
			if err != nil {
				return errors.New("the saved date of the last change is not a number")
			}
			from, sameDate = strconv.FormatInt(ms+1, 10), false
		case !full:
			return nil
		case sameDate: // the next IDs of the same date
		case seen == "":
			return errors.New("HubSpot answered more than 10,000 changes without their dates")
		case seen == from:
			sameDate, lastID = true, "0"
		default:
			from = seen
		}
	}
}
