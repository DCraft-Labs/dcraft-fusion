// Package sap copies entity sets of an SAP OData service, version 2 or 4.
//
// Signed in as a technical (communication) user or with OAuth client credentials, never as a
// person. First load: the pages of each entity set. Changes: the delta link, where the service
// gives one. Deletes: version 4 names them in the delta answer; for version 2, and where there is
// no delta link, all rows are read again and compared.
// Older SAP systems need SAP Gateway with OData services switched on; RFC and IDoc are not read.
// No rights per record are sent.
package sap

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const schema = "sap"

func init() { connect.RegisterSource("sap", open) }

type source struct {
	c, login *appkit.Client
	m        appkit.Mirror
	root     *url.URL
	sets     []string
	client   string // sap-client, or ""
	deltas   bool
	v2       bool
}

// entity is one entity set as $metadata describes it.
type entity struct {
	keys  []string
	types map[string]string // property to its Edm type
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	if err := s.Need("url", "entity_sets"); err != nil {
		return nil, err
	}
	root, err := appkit.CheckURL(strings.TrimRight(s.Str("url"), "/") + "/")
	if err != nil {
		return nil, connect.Fatal(err)
	}
	g := &source{c: appkit.NewClient("SAP", 10), login: appkit.NewClient("SAP sign-in", 1), root: root,
		sets: appkit.Words(s.Str("entity_sets")), client: s.Str("sap_client"), deltas: s.Bool("deltas", true)}
	switch s.Str("auth") {
	case "", "communication user":
		if err := s.Need("username", "password"); err != nil {
			return nil, err
		}
		user, password := s.Str("username"), s.Str("password")
		g.c.Sign = func(_ context.Context, r *http.Request) error {
			r.SetBasicAuth(user, password)
			return nil
		}
	case "oauth client credentials":
		if err := s.Need("token_url", "client_id", "client_secret"); err != nil {
			return nil, err
		}
		endpoint, err := appkit.CheckURL(s.Str("token_url"))
		if err != nil {
			return nil, connect.Fatal(err)
		}
		form := url.Values{"grant_type": {"client_credentials"}}
		if v := s.Str("scope"); v != "" {
			form.Set("scope", v)
		}
		id, secret := s.Str("client_id"), s.Str("client_secret")
		token := &appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
			granted, err := appkit.Grant(ctx, g.login, endpoint.String(), form, id, secret)
			return granted.AccessToken, granted.Life(), err
		}}
		token.Use(g.c)
	default:
		return nil, connect.Fatal(errors.New("choose how to sign in"))
	}
	g.m = appkit.Mirror{Schema: schema,
		Poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 300), 30, 86400)) * time.Second,
		Compare: time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 168)) * time.Hour}
	return g, nil
}

func (g *source) Close() error { g.c.Close(); g.login.Close(); return nil }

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

var named = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// prepare reads $metadata, which tells the version, the keys and the columns.
func (g *source) prepare(ctx context.Context) error {
	_, body, err := g.c.Do(ctx, appkit.Req{Method: http.MethodGet, URL: g.address("$metadata", nil),
		Header: http.Header{"Accept": {"application/xml"}}})
	if err != nil {
		return fmt.Errorf("the description of the service ($metadata): %w", err)
	}
	version, entities, err := parseMetadata(body)
	if err != nil {
		return connect.Fatal(err)
	}
	g.v2, g.m.Kinds = !strings.HasPrefix(version, "4"), nil
	for _, set := range g.sets {
		e, ok := entities[set]
		if !ok || !named.MatchString(set) {
			return connect.Fatal(fmt.Errorf("the service has no entity set %q", set))
		}
		g.m.Kinds = append(g.m.Kinds, g.kind(set, e))
	}
	return nil
}

func parseMetadata(body []byte) (string, map[string]entity, error) {
	type attr struct {
		Name string `xml:"Name,attr"`
		Type string `xml:"Type,attr"`
	}
	var doc struct {
		Version string `xml:"Version,attr"`
		Schemas []struct {
			Namespace string `xml:"Namespace,attr"`
			Alias     string `xml:"Alias,attr"`
			Types     []struct {
				Name       string `xml:"Name,attr"`
				Keys       []attr `xml:"Key>PropertyRef"`
				Properties []attr `xml:"Property"`
			} `xml:"EntityType"`
			Sets []struct {
				Name string `xml:"Name,attr"`
				Type string `xml:"EntityType,attr"`
			} `xml:"EntityContainer>EntitySet"`
		} `xml:"DataServices>Schema"`
	}
	if xml.Unmarshal(body, &doc) != nil || len(doc.Schemas) == 0 {
		return "", nil, errors.New("$metadata is not the description of an OData service")
	}
	types := map[string]entity{}
	for _, s := range doc.Schemas {
		for _, t := range s.Types {
			e := entity{types: map[string]string{}}
			for _, k := range t.Keys {
				e.keys = append(e.keys, k.Name)
			}
			for _, p := range t.Properties {
				e.types[p.Name] = p.Type
			}
			types[s.Namespace+"."+t.Name] = e
			if s.Alias != "" {
				types[s.Alias+"."+t.Name] = e
			}
		}
	}
	sets := map[string]entity{}
	for _, s := range doc.Schemas {
		for _, set := range s.Sets {
			if e, ok := types[set.Type]; ok && len(e.keys) > 0 {
				sets[set.Name] = e
			}
		}
	}
	return doc.Version, sets, nil
}

func (g *source) column(edm string) string {
	switch edm {
	case "Edm.Boolean":
		return connect.Boolean
	case "Edm.Byte", "Edm.SByte", "Edm.Int16", "Edm.Int32":
		return connect.Long
	case "Edm.DateTime", "Edm.DateTimeOffset":
		return connect.Timestamptz
	case "Edm.Date":
		return connect.Date
	}
	// Version 2 writes these as text; version 4 as numbers.
	if !g.v2 {
		switch edm {
		case "Edm.Int64":
			return connect.Long
		case "Edm.Double", "Edm.Single":
			return connect.Double
		}
	}
	return connect.String
}

func (g *source) address(path string, q url.Values) string {
	u := g.root.ResolveReference(&url.URL{Path: path})
	if q == nil {
		q = url.Values{}
	}
	if g.client != "" {
		q.Set("sap-client", g.client)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// follow resolves a link of the service. The login goes to no other host.
func (g *source) follow(link string) (string, error) {
	ref, err := url.Parse(link)
	if err != nil {
		return "", errors.New("SAP answered with a link that is not an address")
	}
	u := g.root.ResolveReference(ref)
	if u.Host != g.root.Host || u.Scheme != g.root.Scheme {
		return "", connect.Fatal(errors.New("SAP answered with a link to another host. Enter the address that the service itself uses"))
	}
	if g.client != "" && !u.Query().Has("sap-client") {
		q := u.Query()
		q.Set("sap-client", g.client)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

type answer struct {
	entries     []map[string]any
	next, delta string
}

func (g *source) get(ctx context.Context, address string) (answer, error) {
	h := http.Header{"Accept": {"application/json"}}
	prefer := []string{}
	if g.deltas {
		prefer = append(prefer, "odata.track-changes")
	}
	if !g.v2 {
		prefer = append(prefer, "odata.maxpagesize=1000")
	}
	if len(prefer) > 0 {
		h.Set("Prefer", strings.Join(prefer, ","))
	}
	var a answer
	_, body, err := g.c.Do(ctx, appkit.Req{Method: http.MethodGet, URL: address, Header: h})
	if err != nil {
		return a, err
	}
	var doc map[string]any
	if err := g.c.Decode(body, &doc); err != nil {
		return a, err
	}
	text := func(m map[string]any, names ...string) string {
		for _, n := range names {
			if s, ok := m[n].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	var list any
	if g.v2 {
		list = doc["d"]
		if d, ok := list.(map[string]any); ok {
			list, a.next, a.delta = d["results"], text(d, "__next"), text(d, "__delta")
		}
	} else {
		list, a.next, a.delta = doc["value"], text(doc, "@odata.nextLink", "@nextLink"), text(doc, "@odata.deltaLink", "@deltaLink")
	}
	items, ok := list.([]any)
	if !ok {
		return a, errors.New("SAP answered without a list of entries")
	}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return a, errors.New("SAP answered with an entry that is not an object")
		}
		a.entries = append(a.entries, m)
	}
	return a, nil
}

var date = regexp.MustCompile(`^/Date\((-?\d+)([+-]\d+)?\)/$`)

// row keeps the described properties and nothing else.
func (g *source) row(e entity, entry map[string]any) map[string]any {
	row := map[string]any{}
	for name, edm := range e.types {
		v, ok := entry[name]
		if !ok {
			continue
		}
		switch x := v.(type) {
		case string:
			if m := date.FindStringSubmatch(x); m != nil {
				if ms, err := strconv.ParseInt(m[1], 10, 64); err == nil {
					v = time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
				}
			}
		case json.Number:
			if g.column(edm) == connect.String {
				v = x.String()
			}
		}
		row[name] = v
	}
	return row
}

func (g *source) kind(set string, e entity) *appkit.Kind {
	columns := map[string]string{}
	for name, edm := range e.types {
		columns[name] = g.column(edm)
	}
	k := &appkit.Kind{Name: set, Keys: e.keys, Columns: columns}
	// Where the deletes are not named for sure, the keys are remembered and compared.
	k.Complete = !g.deltas || g.v2
	k.All = func(ctx context.Context, _ string, emit func([]map[string]any, string) error) (string, error) {
		var q url.Values
		if g.v2 {
			q = url.Values{"$format": {"json"}}
		}
		next := g.address(set, q)
		for {
			a, err := g.get(ctx, next)
			if err != nil {
				return "", err
			}
			rows := make([]map[string]any, len(a.entries))
			for i, entry := range a.entries {
				rows[i] = g.row(e, entry)
			}
			if err := emit(rows, ""); err != nil {
				return "", err
			}
			if a.next == "" {
				if !g.deltas {
					return "", nil
				}
				if a.delta == "" {
					return "", connect.Fatal(fmt.Errorf("the service gives no delta link for %s. Switch \"Use delta links\" off", set))
				}
				return g.follow(a.delta)
			}
			if next, err = g.follow(a.next); err != nil {
				return "", err
			}
		}
	}
	if !g.deltas {
		return k
	}
	k.Changes = func(ctx context.Context, mark string, c appkit.Changes) (string, error) {
		next, err := g.follow(mark)
		if err != nil {
			return "", appkit.ErrMarkGone // the address of the service was changed
		}
		for {
			a, err := g.get(ctx, next)
			if s := appkit.Status(err); s == http.StatusGone || g.v2 && (s == http.StatusBadRequest || s == http.StatusNotFound) {
				return "", appkit.ErrMarkGone
			}
			if err != nil {
				return "", err
			}
			for _, entry := range a.entries {
				if err := g.change(e, entry, c); err != nil {
					return "", err
				}
			}
			if a.next == "" {
				if a.delta == "" {
					return "", appkit.ErrMarkGone
				}
				return g.follow(a.delta)
			}
			if next, err = g.follow(a.next); err != nil {
				return "", err
			}
		}
	}
	return k
}

// change takes one entry of a delta answer.
func (g *source) change(e entity, entry map[string]any, c appkit.Changes) error {
	context, _ := entry["@odata.context"].(string)
	if context == "" {
		context, _ = entry["@context"].(string)
	}
	_, removed := entry["@removed"]
	if !removed {
		_, removed = entry["@odata.removed"]
	}
	if strings.Contains(context, "$link") || strings.Contains(context, "$deletedLink") {
		return nil // a link between two entries, which is not copied
	}
	if removed || strings.Contains(context, "$deletedEntity") {
		key, err := deletedKey(e, entry)
		if err != nil {
			return err
		}
		return c.Delete(key)
	}
	row := g.row(e, entry)
	// A version 2 service may name a deleted entry with its keys alone, in a form that SAP does
	// not describe for JSON. Comparing everything finds it for sure.
	if !slices.ContainsFunc(e.keys, func(k string) bool { return row[k] == nil }) && len(row) > len(e.keys) {
		return c.Put(row)
	}
	if g.v2 {
		return appkit.ErrMarkGone
	}
	return errors.New("SAP answered with a changed entry that has no key")
}

// deletedKey takes the keys from the entry, or from its address, such as Set('1') or Set(A='x',B=2).
func deletedKey(e entity, entry map[string]any) (map[string]any, error) {
	key := map[string]any{}
	for _, k := range e.keys {
		if v := entry[k]; v != nil {
			key[k] = v
		}
	}
	if len(key) == len(e.keys) {
		return key, nil
	}
	wrong := errors.New("SAP named a deleted entry without its keys")
	id := ""
	for _, name := range []string{"@odata.id", "@id", "id"} {
		if s, ok := entry[name].(string); ok && s != "" {
			id = s
			break
		}
	}
	// The address before the entry is cut off; a slash inside a key value stays.
	if at := strings.Index(id, "("); at >= 0 {
		id = id[strings.LastIndex(id[:at], "/")+1:]
	}
	open := strings.Index(id, "(")
	if open < 0 || !strings.HasSuffix(id, ")") {
		return nil, wrong
	}
	var parts []string
	inside, quoted, start := id[open+1:len(id)-1], false, 0
	for i, r := range inside {
		switch {
		case r == '\'':
			quoted = !quoted
		case r == ',' && !quoted:
			parts, start = append(parts, inside[start:i]), i+1
		}
	}
	parts = append(parts, inside[start:])
	for _, part := range parts {
		name, value, ok := strings.Cut(part, "=")
		if !ok || strings.HasPrefix(part, "'") {
			name, value = e.keys[0], part
		}
		if v, err := url.PathUnescape(value); err == nil {
			value = v
		}
		if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
			key[name] = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
		} else {
			key[name] = json.Number(value)
		}
	}
	for _, k := range e.keys {
		if key[k] == nil {
			return nil, wrong
		}
	}
	return key, nil
}
