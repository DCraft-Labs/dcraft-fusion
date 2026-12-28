// Package notion copies the pages that are shared with a Notion integration.
//
// Signed in with the secret of an internal integration. Pages are found by the search (by the date
// of the last change) and by asking every data source for its rows, because Notion says that the
// search alone is not a complete list. A page that is no longer listed is deleted only after Notion
// answers that it is in the bin or cannot be seen any more.
// Notion does not tell through its API who may see a page, so no rights are sent.
package notion

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const (
	schema  = "notion"
	version = "2026-03-11"
	// Notion rounds the date of the last change to the minute.
	overlap  = 2 * time.Minute
	depth    = 5
	together = 4
)

var base = "https://api.notion.com" // tests use their own

func init() { connect.RegisterSource("notion", open) }

type source struct {
	c       *appkit.Client
	m       appkit.Mirror
	content bool
	longest int
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	if err := s.Need("token"); err != nil {
		return nil, err
	}
	token := s.Str("token")
	// Notion allows about 3 requests in one second.
	g := &source{c: appkit.NewClient("Notion", 3), content: s.Bool("read_content", true),
		longest: appkit.Between(s.Int("max_text_kb", 500), 1, 3000) << 10}
	g.c.Sign = func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Notion-Version", version)
		return nil
	}
	g.m = appkit.Mirror{Schema: schema,
		Poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 60), 30, 3600)) * time.Second,
		Compare: time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 168)) * time.Hour}
	g.m.Kinds = []*appkit.Kind{g.pages()}
	if s.Bool("users", false) {
		g.m.Kinds = append(g.m.Kinds, g.users())
	}
	return g, nil
}

func (g *source) Close() error { g.c.Close(); return nil }

func (g *source) Check(ctx context.Context) error {
	_, err := g.Discover(ctx)
	return err
}

// Discover leaves the text out: it would be read for a hundred pages to learn nothing.
func (g *source) Discover(ctx context.Context) ([]connect.Table, error) {
	defer func(was bool) { g.content = was }(g.content)
	g.content = false
	return g.m.Discover(ctx)
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.m.Read(ctx, f) }

type page struct {
	Object     string
	ID         string
	URL        string
	InTrash    bool                `json:"in_trash"`
	Created    string              `json:"created_time"`
	Edited     string              `json:"last_edited_time"`
	CreatedBy  struct{ ID string } `json:"created_by"`
	EditedBy   struct{ ID string } `json:"last_edited_by"`
	Parent     map[string]any
	Properties map[string]map[string]any
}

type answer struct {
	Results []json.RawMessage
	HasMore bool   `json:"has_more"`
	Next    string `json:"next_cursor"`
	Status  *struct {
		Type string
	} `json:"request_status"`
}

// walk reads a list that is asked with POST.
func (g *source) walk(ctx context.Context, path string, ask map[string]any, emit func(found []json.RawMessage) (bool, error)) error {
	ask["page_size"] = 100
	for {
		var a answer
		if _, err := g.c.JSON(ctx, http.MethodPost, base+path, ask, &a); err != nil {
			return err
		}
		more, err := emit(a.Results)
		if err != nil || !more || !a.HasMore || a.Next == "" {
			return err
		}
		ask["start_cursor"] = a.Next
	}
}

func (g *source) decode(raw []json.RawMessage) ([]page, error) {
	out := make([]page, len(raw))
	for i, r := range raw {
		if err := g.c.Decode(r, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func search(object string) map[string]any {
	return map[string]any{"filter": map[string]any{"property": "object", "value": object},
		"sort": map[string]any{"timestamp": "last_edited_time", "direction": "descending"}}
}

func (g *source) pages() *appkit.Kind {
	columns := map[string]string{"id": connect.String, "title": connect.String, "url": connect.String,
		"parent_type": connect.String, "parent_id": connect.String, "created_time": connect.Timestamptz,
		"last_edited_time": connect.Timestamptz, "created_by": connect.String, "last_edited_by": connect.String,
		"properties": connect.String, "text": connect.String, "text_cut": connect.Boolean}
	return &appkit.Kind{Name: "pages", Keys: []string{"id"}, Columns: columns, Complete: true, Gone: g.gone,
		Start: func(context.Context) (string, error) { return stamp(g.c.Time()), nil },
		All: func(ctx context.Context, _ string, emit func([]map[string]any, string) error) (string, error) {
			seen := map[string]bool{}
			put := func(raw []json.RawMessage) (bool, error) {
				found, err := g.decode(raw)
				if err != nil {
					return false, err
				}
				fresh := found[:0]
				for _, p := range found {
					if p.Object == "page" && !p.InTrash && !seen[p.ID] {
						seen[p.ID] = true
						fresh = append(fresh, p)
					}
				}
				rows, err := g.rows(ctx, fresh)
				if err != nil {
					return false, err
				}
				return true, emit(rows, "")
			}
			// The rows of data sources first: that list is complete.
			var sources []string
			err := g.walk(ctx, "/v1/search", search("data_source"), func(raw []json.RawMessage) (bool, error) {
				found, err := g.decode(raw)
				for _, d := range found {
					sources = append(sources, d.ID)
				}
				return true, err
			})
			if err != nil {
				return "", err
			}
			for _, id := range sources {
				err := g.walk(ctx, "/v1/data_sources/"+url.PathEscape(id)+"/query", map[string]any{}, put)
				if err != nil && appkit.Status(err) != http.StatusNotFound { // removed since the search
					return "", err
				}
			}
			return "", g.walk(ctx, "/v1/search", search("page"), put)
		},
		Changes: func(ctx context.Context, mark string, c appkit.Changes) (string, error) {
			since, err := time.Parse(time.RFC3339, mark)
			if err != nil {
				return "", appkit.ErrMarkGone
			}
			next := stamp(g.c.Time())
			err = g.walk(ctx, "/v1/search", search("page"), func(raw []json.RawMessage) (bool, error) {
				found, err := g.decode(raw)
				if err != nil {
					return false, err
				}
				more := true
				fresh := found[:0]
				for _, p := range found {
					edited, err := time.Parse(time.RFC3339Nano, p.Edited)
					if err == nil && edited.Before(since.Add(-overlap)) {
						more = false
						break
					}
					if !p.InTrash {
						fresh = append(fresh, p)
					}
				}
				rows, err := g.rows(ctx, fresh)
				for _, row := range rows {
					if err == nil {
						err = c.Put(row)
					}
				}
				return more, err
			})
			if err != nil {
				return "", err
			}
			// What went into the bin is listed apart.
			return next, g.walk(ctx, "/v1/search", map[string]any{"filter": map[string]any{"in_trash": true},
				"sort": map[string]any{"timestamp": "last_edited_time", "direction": "descending"}},
				func(raw []json.RawMessage) (bool, error) {
					found, err := g.decode(raw)
					if err != nil {
						return false, err
					}
					for _, p := range found {
						edited, err := time.Parse(time.RFC3339Nano, p.Edited)
						if err == nil && edited.Before(since.Add(-overlap)) {
							return false, nil
						}
						if p.Object == "page" && p.InTrash {
							if err := c.Delete(map[string]any{"id": p.ID}); err != nil {
								return false, err
							}
						}
					}
					return true, nil
				})
		},
	}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// gone asks for every page that the lists no longer name.
func (g *source) gone(ctx context.Context, keys []map[string]any) ([]map[string]any, error) {
	var out []map[string]any
	for _, key := range keys {
		id, _ := key["id"].(string)
		var p page
		switch err := g.c.Get(ctx, base+"/v1/pages/"+url.PathEscape(id), &p); {
		case appkit.Status(err) == http.StatusNotFound: // deleted, or no longer shared with us
			out = append(out, key)
		case err != nil:
			return nil, err
		case p.InTrash:
			out = append(out, key)
		}
	}
	return out, nil
}

// rows reads the text of several pages at once.
func (g *source) rows(ctx context.Context, pages []page) ([]map[string]any, error) {
	rows := make([]map[string]any, len(pages))
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(together)
	for i, p := range pages {
		row := p.row()
		rows[i] = row
		if !g.content {
			continue
		}
		group.Go(appkit.Calm(func() error {
			var text strings.Builder
			cut := false
			err := g.text(ctx, p.ID, 0, &text, &cut)
			if appkit.Status(err) == http.StatusNotFound { // removed while we read
				err = nil
			}
			row["text"], row["text_cut"] = text.String(), cut
			return err
		}))
	}
	return rows, group.Wait()
}

// text adds the plain text of the blocks below id. Pages and data sources below are not followed:
// they are rows of their own.
func (g *source) text(ctx context.Context, id string, level int, out *strings.Builder, cut *bool) error {
	cursor := ""
	for {
		q := url.Values{"page_size": {"100"}}
		if cursor != "" {
			q.Set("start_cursor", cursor)
		}
		var a struct {
			Results []map[string]any
			HasMore bool   `json:"has_more"`
			Next    string `json:"next_cursor"`
		}
		if err := g.c.Get(ctx, base+"/v1/blocks/"+url.PathEscape(id)+"/children?"+q.Encode(), &a); err != nil {
			return err
		}
		for _, b := range a.Results {
			kind, _ := b["type"].(string)
			inner, _ := b[kind].(map[string]any)
			if line := plainText(inner["rich_text"]); line != "" {
				if out.Len()+len(line)+1 > g.longest {
					*cut = true
					return nil
				}
				out.WriteString(line)
				out.WriteByte('\n')
			}
			if more, _ := b["has_children"].(bool); more && kind != "child_page" && kind != "child_database" {
				if level >= depth {
					*cut = true
					continue
				}
				child, _ := b["id"].(string)
				if err := g.text(ctx, child, level+1, out, cut); err != nil {
					return err
				}
			}
		}
		if cursor = a.Next; !a.HasMore || cursor == "" || *cut && out.Len()+1 >= g.longest {
			return nil
		}
	}
}

func plainText(v any) string {
	list, _ := v.([]any)
	var out strings.Builder
	for _, item := range list {
		m, _ := item.(map[string]any)
		s, _ := m["plain_text"].(string)
		out.WriteString(s)
	}
	return out.String()
}

// value makes the value of a property plain: text instead of rich text, names instead of options.
func value(p map[string]any) any {
	kind, _ := p["type"].(string)
	switch v := p[kind].(type) {
	case []any:
		if kind == "title" || kind == "rich_text" {
			return plainText(v)
		}
		out := []any{}
		for _, item := range v {
			m, _ := item.(map[string]any)
			switch {
			case m["name"] != nil:
				out = append(out, m["name"])
			case m["id"] != nil:
				out = append(out, m["id"])
			default:
				out = append(out, item)
			}
		}
		return out
	case map[string]any:
		if name, ok := v["name"]; ok {
			return name
		}
		return v
	default:
		return v
	}
}

func (p page) row() map[string]any {
	parentType, _ := p.Parent["type"].(string)
	parentID, _ := p.Parent[parentType].(string)
	names := make([]string, 0, len(p.Properties))
	for name := range p.Properties {
		names = append(names, name)
	}
	slices.Sort(names)
	title, values := "", map[string]any{}
	for _, name := range names {
		v := value(p.Properties[name])
		if p.Properties[name]["type"] == "title" {
			title, _ = v.(string)
		}
		values[name] = v
	}
	return map[string]any{"id": p.ID, "title": title, "url": p.URL, "parent_type": parentType, "parent_id": parentID,
		"created_time": p.Created, "last_edited_time": p.Edited, "created_by": p.CreatedBy.ID, "last_edited_by": p.EditedBy.ID,
		"properties": values}
}

func (g *source) users() *appkit.Kind {
	return &appkit.Kind{Name: "users", Keys: []string{"id"}, Complete: true,
		Columns: map[string]string{"id": connect.String, "name": connect.String, "type": connect.String, "email": connect.String},
		All: func(ctx context.Context, _ string, emit func([]map[string]any, string) error) (string, error) {
			cursor := ""
			for {
				q := url.Values{"page_size": {"100"}}
				if cursor != "" {
					q.Set("start_cursor", cursor)
				}
				var a struct {
					Results []struct {
						ID, Name, Type string
						Person         struct{ Email string }
					}
					HasMore bool   `json:"has_more"`
					Next    string `json:"next_cursor"`
				}
				if err := g.c.Get(ctx, base+"/v1/users?"+q.Encode(), &a); err != nil {
					if appkit.Status(err) == http.StatusForbidden {
						err = connect.Fatal(errors.New("the integration may not read the members. Give it that capability, or switch \"Also copy the members\" off"))
					}
					return "", err
				}
				rows := make([]map[string]any, len(a.Results))
				for i, u := range a.Results {
					rows[i] = map[string]any{"id": u.ID, "name": u.Name, "type": u.Type, "email": u.Person.Email}
				}
				if err := emit(rows, ""); err != nil {
					return "", err
				}
				if cursor = a.Next; !a.HasMore || cursor == "" {
					return "", nil
				}
			}
		},
	}
}
