// Package mcptool turns the answers of read-only tools of an MCP server into rows.
//
// A table names a tool, its arguments, where the list is in the answer and which field is the key.
// The tool is called again every time: new and changed items become rows, and where the answer
// holds every item, missing ones are deleted. A tool that does not say that it only reads is not
// called unless the owner of the source says so. No rights are sent: a tool tells none.
package mcptool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const (
	schema   = "mcp_tool"
	maxPages = 10_000
)

func init() { connect.RegisterSource("mcp_tool", open) }

type table struct {
	Name      string         `json:"name"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
	Items     string         `json:"items"` // such as data.results; empty when the answer is the list
	Key       any            `json:"key"`   // a field, or a list of fields
	Page      *struct {
		Argument string `json:"argument"`
		Next     string `json:"next"` // where the answer says what to ask with next
	} `json:"page"`
	Complete bool `json:"complete"` // the tool lists everything, so that a missing item was deleted
}

func (t table) keys() []string {
	if s, ok := t.Key.(string); ok && s != "" {
		return []string{s}
	}
	list, _ := t.Key.([]any)
	var out []string
	for _, v := range list {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

type source struct {
	mcp    server
	login  *appkit.Client
	m      appkit.Mirror
	tables []table
	reads  bool // the owner says that the tools only read
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	if err := s.Need("url", "tables"); err != nil {
		return nil, err
	}
	address, err := appkit.CheckURL(s.Str("url"))
	if err != nil {
		return nil, connect.Fatal(err)
	}
	g := &source{mcp: server{c: appkit.NewClient("MCP server", float64(appkit.Between(s.Int("requests_per_second", 5), 1, 1000))), url: address.String()}, login: appkit.NewClient("MCP sign-in", 1),
		reads: s.Bool("tool_only_reads", false)}
	if err := json.Unmarshal([]byte(s.Str("tables")), &g.tables); err != nil || len(g.tables) == 0 {
		return nil, connect.Fatal(errors.New("the tables are not a JSON list with at least one entry"))
	}
	names := map[string]bool{}
	for _, t := range g.tables {
		if t.Name == "" || t.Tool == "" || len(t.keys()) == 0 || names[t.Name] {
			return nil, connect.Fatal(errors.New("every table needs a name of its own, a tool and a key"))
		}
		if t.Page != nil && (t.Page.Argument == "" || t.Page.Next == "") {
			return nil, connect.Fatal(fmt.Errorf("%s: \"page\" needs \"argument\" and \"next\"", t.Name))
		}
		names[t.Name] = true
	}
	switch s.Str("auth") {
	case "", "bearer token":
		if token := s.Str("token"); token != "" {
			g.mcp.c.Sign = func(_ context.Context, r *http.Request) error {
				r.Header.Set("Authorization", "Bearer "+token)
				return nil
			}
		}
	case "oauth client credentials":
		if err := s.Need("token_url", "client_id", "client_secret"); err != nil {
			return nil, err
		}
		endpoint, err := appkit.CheckURL(s.Str("token_url"))
		if err != nil {
			return nil, connect.Fatal(err)
		}
		// The token is asked for this server and no other (RFC 8707).
		form := url.Values{"grant_type": {"client_credentials"}, "resource": {address.String()}}
		if v := s.Str("scope"); v != "" {
			form.Set("scope", v)
		}
		id, secret := s.Str("client_id"), s.Str("client_secret")
		token := &appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
			granted, err := appkit.Grant(ctx, g.login, endpoint.String(), form, id, secret)
			return granted.AccessToken, granted.Life(), err
		}}
		token.Use(g.mcp.c)
	case "none":
	default:
		return nil, connect.Fatal(errors.New("choose how to sign in"))
	}
	g.m = appkit.Mirror{Schema: schema,
		Poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 300), 30, 86400)) * time.Second,
		Compare: time.Hour}
	for _, t := range g.tables {
		g.m.Kinds = append(g.m.Kinds, g.kind(t))
	}
	return g, nil
}

func (g *source) Close() error { g.mcp.c.Close(); g.login.Close(); return nil }

func (g *source) Check(ctx context.Context) error {
	_, err := g.Discover(ctx)
	return err
}

func (g *source) Discover(ctx context.Context) ([]connect.Table, error) {
	if err := g.allowed(ctx); err != nil {
		return nil, appkit.Explain(err)
	}
	return g.m.Discover(ctx)
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.read(ctx, f) }

func (g *source) read(ctx context.Context, f appkit.Feed) error {
	if err := g.allowed(ctx); err != nil {
		return appkit.Explain(err)
	}
	return g.m.Read(ctx, f)
}

// allowed refuses tools that may change something. What a server says about its tool is only its
// own claim; the owner of the source chose the server.
func (g *source) allowed(ctx context.Context) error {
	type tool struct {
		Name        string
		Annotations *struct {
			ReadOnly    bool  `json:"readOnlyHint"`
			Destructive *bool `json:"destructiveHint"`
		}
	}
	tools := map[string]tool{}
	cursor := ""
	for range maxPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var out struct {
			Tools []tool
			Next  string `json:"nextCursor"`
		}
		if err := g.mcp.call(ctx, "tools/list", "", params, &out); err != nil {
			return err
		}
		for _, t := range out.Tools {
			tools[t.Name] = t
		}
		if cursor = out.Next; cursor == "" {
			break
		}
	}
	for _, t := range g.tables {
		found, ok := tools[t.Tool]
		if !ok {
			return connect.Fatal(fmt.Errorf("the server has no tool %q", t.Tool))
		}
		a := found.Annotations
		if a != nil && a.ReadOnly {
			continue
		}
		if a != nil && a.Destructive != nil && *a.Destructive {
			return connect.Fatal(fmt.Errorf("the tool %q says that it destroys things. It is never called", t.Tool))
		}
		if !g.reads {
			return connect.Fatal(fmt.Errorf("the tool %q does not say that it only reads. If you know that it does, switch on \"These tools only read\"", t.Tool))
		}
	}
	return nil
}

func (g *source) kind(t table) *appkit.Kind {
	return &appkit.Kind{Name: t.Name, Keys: t.keys(), Complete: t.Complete,
		All: func(ctx context.Context, _ string, emit func([]map[string]any, string) error) (string, error) {
			err := appkit.Pages{Most: maxPages,
				Fetch: func(ctx context.Context, at any, limit int64) (appkit.Page, error) { return g.page(ctx, t, at, limit) },
				Take:  func(rows []map[string]any, _ any) error { return emit(rows, "") },
			}.Read(ctx, nil)
			if errors.Is(err, appkit.ErrCircle) || errors.Is(err, appkit.ErrEndless) {
				// An endless or unfinished list must not delete anything.
				err = errors.New("the pages of the tool do not end")
			}
			return "", err
		},
	}
}

// page calls the tool for one page. at is what the answer before named, nil for the first page.
func (g *source) page(ctx context.Context, t table, from any, limit int64) (p appkit.Page, err error) {
	arguments := map[string]any{}
	maps.Copy(arguments, t.Arguments)
	if from != nil {
		arguments[t.Page.Argument] = from
	}
	g.mcp.limit = limit
	answer, err := g.answer(ctx, t.Tool, arguments)
	if err != nil {
		return p, err
	}
	p.Size = g.mcp.size
	if p.Rows, err = items(answer, t.Items); err != nil {
		return p, connect.Fatal(fmt.Errorf("%s: %w", t.Name, err))
	}
	if t.Page != nil {
		if p.Next = at(answer, t.Page.Next); p.Next == "" || p.Next == false {
			p.Next = nil
		}
	}
	return p, nil
}

// answer calls the tool and returns the JSON value that it gave.
func (g *source) answer(ctx context.Context, tool string, arguments map[string]any) (any, error) {
	var out struct {
		ResultType string          `json:"resultType"`
		IsError    bool            `json:"isError"`
		Structured json.RawMessage `json:"structuredContent"`
		Content    []struct{ Type, Text string }
	}
	if err := g.mcp.call(ctx, "tools/call", tool, map[string]any{"name": tool, "arguments": arguments}, &out); err != nil {
		return nil, err
	}
	if out.IsError { // its text may hold content, so it is not repeated
		return nil, fmt.Errorf("the tool %q answered with an error", tool)
	}
	if out.ResultType != "" && out.ResultType != "complete" {
		return nil, connect.Fatal(fmt.Errorf("the tool %q asks for more input, which this source cannot give", tool))
	}
	var v any
	if len(out.Structured) > 0 && string(out.Structured) != "null" {
		return v, g.mcp.c.Decode(out.Structured, &v)
	}
	for _, c := range out.Content {
		if c.Type == "text" {
			d := json.NewDecoder(strings.NewReader(c.Text))
			d.UseNumber()
			if d.Decode(&v) == nil {
				return v, nil
			}
		}
	}
	return nil, connect.Fatal(fmt.Errorf("the tool %q gave no JSON, so there are no rows to read", tool))
}

// at follows a path such as data.results.
func at(v any, path string) any {
	if path == "" {
		return v
	}
	for _, part := range strings.Split(path, ".") {
		m, _ := v.(map[string]any)
		v = m[part]
	}
	return v
}

func items(answer any, path string) ([]map[string]any, error) {
	list, ok := at(answer, path).([]any)
	if !ok {
		return nil, fmt.Errorf("there is no list at %q in the answer of the tool", path)
	}
	rows := make([]map[string]any, len(list))
	for i, item := range list {
		if rows[i], ok = item.(map[string]any); !ok {
			return nil, errors.New("an item of the list is not an object")
		}
	}
	return rows, nil
}
