package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"dcraft/platform/internal/connect/appkit"
)

const mostPages = 1_000_000

// list asks for every page of a table. since is the value for the cursor, "" for everything. at
// says where to go on after a restart; take gets the rows and the place of the next page.
func (g *source) list(ctx context.Context, t *Table, since, at string, take func(rows []map[string]any, next string) error) error {
	var taken error
	err := appkit.Pages{Most: mostPages, AtOnce: g.atOnce, Guess: t.guess,
		Fetch: func(ctx context.Context, at any, limit int64) (appkit.Page, error) {
			return g.page(ctx, t, since, at.(string), limit)
		},
		Take: func(rows []map[string]any, next any) error {
			place, _ := next.(string)
			taken = take(rows, place)
			return taken
		}}.Read(ctx, at)
	switch {
	case err == nil || err == taken:
		return err
	case errors.Is(err, appkit.ErrCircle):
		return fmt.Errorf("%s: the API leads in a circle: it gave the same next page twice", t.Name)
	}
	return fmt.Errorf("%s: %w", t.Name, err)
}

func (g *source) page(ctx context.Context, t *Table, since, at string, limit int64) (p appkit.Page, err error) {
	address, err := g.address(t, since, at)
	if err != nil {
		return p, err
	}
	res, body, err := g.c.Do(ctx, appkit.Req{Method: http.MethodGet, URL: address, Header: http.Header{"Accept": {"application/json"}}, Limit: limit})
	if err != nil {
		return p, err
	}
	var answer any
	if err := g.c.Decode(body, &answer); err != nil {
		return p, err
	}
	p.Size = len(body)
	if p.Rows, err = items(t, answer); err != nil {
		return p, err
	}
	next, err := g.next(t, at, len(p.Rows), answer, res.Header)
	if next != "" {
		p.Next = next
	}
	return p, err
}

// guess is the place of the n-th page after the next one, where places are numbers. A page that is not
// full is probably the last one.
func (t *Table) guess(p appkit.Page, n int) any {
	next, err := strconv.Atoi(fmt.Sprint(p.Next))
	if err != nil || len(p.Rows) < t.Paging.Size {
		return nil
	}
	switch t.Paging.Type {
	case "page":
		return strconv.Itoa(next + n)
	case "offset":
		return strconv.Itoa(next + n*len(p.Rows))
	}
	return nil
}

func (g *source) address(t *Table, since, at string) (string, error) {
	u := g.base.JoinPath(t.Path)
	if at != "" && (t.Paging.Type == "link" || t.Paging.Type == "next_url") {
		next, err := g.base.Parse(at)
		if err != nil {
			return "", errors.New("the API gave a wrong address for its next page")
		}
		u = next
	}
	q := u.Query()
	if at == "" || t.Paging.Type != "link" && t.Paging.Type != "next_url" {
		for k, v := range t.Query {
			q.Set(k, v)
		}
		if t.Paging.SizeParam != "" {
			q.Set(t.Paging.SizeParam, strconv.Itoa(t.Paging.Size))
		}
		if since != "" {
			q.Set(t.Cursor.Param, since)
		}
		switch t.Paging.Type {
		case "page", "offset":
			if at == "" {
				at = strconv.Itoa(*t.Paging.First)
			}
			q.Set(t.Paging.Param, at)
		case "cursor":
			if at != "" {
				q.Set(t.Paging.Param, at)
			}
		}
	}
	if g.keyParam != "" {
		q.Set(g.keyParam, g.key)
	}
	u.RawQuery = q.Encode()
	// The login goes along with the request, so it must stay with the API.
	if u.Scheme != g.base.Scheme || u.Host != g.base.Host || u.User != nil {
		return "", errors.New("the API sent us to another host for its next page, which is refused")
	}
	return u.String(), nil
}

// at finds a value by its path, such as "meta.next".
func at(v any, path string) (any, bool) {
	if path == "" {
		return v, true
	}
	for _, name := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[name]; !ok {
			return nil, false
		}
	}
	return v, true
}

// items finds the rows. An answer without a list is an error and never "no rows".
func items(t *Table, answer any) ([]map[string]any, error) {
	v, _ := at(answer, t.Items)
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("the answer has no list at %q", t.Items)
	}
	out := make([]map[string]any, len(list))
	for i, one := range list {
		if out[i], ok = one.(map[string]any); !ok {
			return nil, errors.New("the list holds something that is not an object")
		}
	}
	return out, nil
}

var nextLink = regexp.MustCompile(`<([^>]*)>\s*((?:;[^,]*)*)`)
var relNext = regexp.MustCompile(`(?i);\s*rel\s*=\s*"?(?:[^",;]*\s)?next(?:\s[^",;]*)?"?`)

func (g *source) next(t *Table, now string, rows int, answer any, h http.Header) (string, error) {
	switch p := t.Paging; p.Type {
	case "page", "offset":
		if rows == 0 {
			return "", nil
		}
		n := *p.First
		if now != "" {
			var err error
			if n, err = strconv.Atoi(now); err != nil {
				return "", errors.New("the stored place is wrong")
			}
		}
		if p.Type == "page" {
			return strconv.Itoa(n + 1), nil
		}
		return strconv.Itoa(n + rows), nil
	case "cursor", "next_url":
		v, _ := at(answer, p.Next)
		switch v := v.(type) {
		case nil:
			return "", nil
		case string:
			return g.strip(p.Type, v), nil
		case json.Number:
			return v.String(), nil
		case bool:
			if !v {
				return "", nil
			}
		}
		return "", fmt.Errorf("the value at %q does not name a next page", p.Next)
	case "link": // RFC 8288
		for _, line := range h.Values("Link") {
			for _, m := range nextLink.FindAllStringSubmatch(line, -1) {
				if relNext.MatchString(m[2]) {
					return g.strip(p.Type, m[1]), nil
				}
			}
		}
	}
	return "", nil
}

// strip takes the key out of an address before it is remembered.
func (g *source) strip(kind, address string) string {
	if kind != "cursor" && g.keyParam != "" {
		if u, err := url.Parse(address); err == nil {
			q := u.Query()
			q.Del(g.keyParam)
			u.RawQuery = q.Encode()
			return u.String()
		}
	}
	return address
}

// plain writes a value for a column: nested values become JSON text.
func plain(v any) any {
	switch v.(type) {
	case map[string]any, []any:
		var b bytes.Buffer
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		if e.Encode(v) != nil {
			return nil
		}
		return strings.TrimSpace(b.String())
	}
	return v
}
