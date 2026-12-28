// Package servicenow reads knowledge articles, their attachments and chosen tables from
// ServiceNow, and who may read them.
// https://www.servicenow.com/docs/r/api-reference/rest-apis/c_TableAPI.html
package servicenow

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docread"
)

const (
	schema        = "servicenow"
	articlesTable = "articles"
	filesTable    = "attachments"
	knowledge     = "kb_knowledge" // where ServiceNow keeps the articles
	attached      = "sys_attachment"
)

func init() { connect.RegisterSource("servicenow", open) }

type source struct {
	base, site string
	articles   bool
	names      []string // of the chosen tables
	rules      map[string]*rule
	poll       time.Duration
	people     time.Duration
	compare    time.Duration
	maxFile    int64
	maxText    int
	most       int // rows of one table whose IDs can be remembered
	often      int // for each so many IDs, 15 seconds pass until the state is stored again
	c          *appkit.Client

	chains map[string][]string // table to itself and the tables that it extends
	added  []string            // conditions that the customer added to user criteria
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	g, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return docread.With(g, s)
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("url"); err != nil {
		return nil, err
	}
	u, err := appkit.CheckURL(s.Str("url"))
	if err != nil {
		return nil, connect.Fatal(err)
	}
	g := &source{base: u.Scheme + "://" + u.Host, site: strings.ToLower(u.Host), articles: s.Bool("knowledge", true),
		poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 30), 10, 86400)) * time.Second,
		people:  time.Duration(appkit.Between(s.Int("people_seconds", 60), 30, 86400)) * time.Second,
		compare: time.Duration(appkit.Between(s.Int("compare_minutes", 30), 10, 10080)) * time.Minute,
		maxFile: int64(appkit.Between(s.Int("max_file_mb", 25), 1, 100)) << 20,
		maxText: appkit.Between(s.Int("max_text_kb", 1000), 1, 3000) << 10,
		most:    300_000,
		often:   20_000,
		c:       appkit.NewClient("ServiceNow", 8)}
	for _, name := range appkit.Words(s.Str("tables")) {
		name = strings.ToLower(name)
		switch {
		case name == knowledge:
			return nil, connect.Fatal(errors.New("knowledge articles have their own switch. Take kb_knowledge out of the list of tables"))
		case !tableName.MatchString(name) || slices.Contains([]string{articlesTable, filesTable, appkit.AccessTable, appkit.PrincipalsTable}, name):
			return nil, connect.Fatal(fmt.Errorf("%.80q is not the name of a table in ServiceNow, such as incident", name))
		case !slices.Contains(g.names, name):
			g.names = append(g.names, name)
		}
	}
	if !g.articles && len(g.names) == 0 {
		return nil, connect.Fatal(errors.New("nothing is chosen: switch on the knowledge articles or name a table"))
	}
	if g.rules, err = readRules(s.Str("rules"), g.names); err != nil {
		return nil, connect.Fatal(err)
	}
	return g, g.login(s)
}

func (g *source) login(s connect.Settings) error {
	if s.Str("auth") != "oauth" {
		if err := s.Need("username", "password"); err != nil {
			return err
		}
		basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(s.Str("username")+":"+s.Str("password")))
		g.c.Sign = func(_ context.Context, r *http.Request) error { r.Header.Set("Authorization", basic); return nil }
		return nil
	}
	if err := s.Need("client_id", "client_secret"); err != nil {
		return err
	}
	// https://www.servicenow.com/docs/r/platform-security/authentication/client-credentials-grant-workflow.html
	(&appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		got, err := appkit.Grant(ctx, g.c, g.base+"/oauth_token.do", url.Values{"grant_type": {"client_credentials"},
			"client_id": {s.Str("client_id")}, "client_secret": {s.Str("client_secret")}}, "", "")
		return got.AccessToken, got.Life(), err
	}}).Use(g.c)
	return nil
}

func (g *source) Close() error { g.c.Close(); return nil }

func (g *source) name(kind, id string) string { return "servicenow/" + g.site + "/" + kind + "/" + id }

func (g *source) Check(ctx context.Context) error { return appkit.Explain(g.check(ctx)) }

func (g *source) check(ctx context.Context) error {
	if _, err := g.prepare(ctx); err != nil {
		return err
	}
	// The large tables are only tried. Reading them completely shows later whether rows are hidden.
	try := []ask{users, members, holders}
	if g.articles {
		try = append(try, ask{table: attached, need: []string{"table_sys_id"}}, ask{table: knowledge, need: neededOfArticle})
	}
	for i, a := range small {
		if i >= 2 && !g.articles { // people, groups and roles matter for every table
			break
		}
		a.fields = a.need
		err := g.rows(ctx, a, "", func([]record) error { return nil })
		if err != nil && !(a.table == settings.table && unreadable(err)) {
			return err
		}
	}
	for _, n := range g.names {
		try = append(try, ask{table: n, need: []string{"sys_updated_on"}})
	}
	for _, a := range try {
		a.fields, a.size = a.need, 5
		list, err := g.page(ctx, a, "", a.size)
		if err != nil {
			return err
		}
		if err := a.complete(list); err != nil {
			return err
		}
		if len(list) < a.size {
			if total, err := g.count(ctx, a, ""); err != nil {
				return err
			} else if total > len(list) {
				return a.hidden(total - len(list))
			}
		}
	}
	return nil
}

func (g *source) Discover(ctx context.Context) ([]connect.Table, error) {
	tables, err := g.prepare(ctx)
	if err != nil {
		return nil, appkit.Explain(err)
	}
	out := []connect.Table{appkit.AccessLayout(schema), appkit.PrincipalsLayout(schema)}
	for _, t := range tables {
		out = append(out, t.layout())
		if t.name == articlesTable {
			out = append(out, fileLayout())
		}
	}
	return out, nil
}
