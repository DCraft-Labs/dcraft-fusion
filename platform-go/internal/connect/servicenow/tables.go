package servicenow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"regexp"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

var tableName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,79}$`)

// rule is what the customer says about who may read the rows of a table.
//
// ServiceNow decides that with access rules (sys_security_acl): roles, conditions and scripts, for
// tables and for columns, with rules that forbid, and with business rules that change every
// question before it runs. Scripts look at the session and at other records, and there is no
// question to ServiceNow that tells who may read a row. So it cannot be worked out from outside,
// and without a rule nobody sees the rows of a table.
// https://www.servicenow.com/docs/r/platform-security/access-control/exploring-access-control-list.html
type rule struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"` // what is copied: single columns can have access rules of their own
	People  []string `json:"people"`  // columns that lead to people
	Groups  []string `json:"groups"`  // columns that lead to groups
	Roles   []string `json:"roles"`
}

const (
	noRule = "ServiceNow decides row by row, with rules and scripts that cannot be worked out from outside, who may read this table. " +
		"Enter a rule of your own for the table to show its rows"
	ownRule = "who may see this row was decided by the rule that was entered for this source, not by the access rules of ServiceNow"
)

func readRules(text string, tables []string) (map[string]*rule, error) {
	out := map[string]*rule{}
	if text == "" {
		return out, nil
	}
	var list []*rule
	d := json.NewDecoder(strings.NewReader(text))
	d.DisallowUnknownFields()
	if d.Decode(&list) != nil || d.More() {
		return nil, errors.New(`the rules are not a JSON list such as [{"table": "incident", "columns": ["number", "short_description"], "people": ["caller_id"], "groups": ["assignment_group"], "roles": ["itil"]}]`)
	}
	for _, r := range list {
		switch {
		case r == nil || !slices.Contains(tables, r.Table):
			return nil, errors.New("a rule names a table that is not in the list of tables")
		case out[r.Table] != nil:
			return nil, fmt.Errorf("there are two rules for the table %s", r.Table)
		case len(r.Columns) == 0:
			return nil, fmt.Errorf("the rule for %s must name the columns to copy. The people it names see all of them", r.Table)
		case len(r.People)+len(r.Groups)+len(r.Roles) == 0:
			return nil, fmt.Errorf("the rule for %s names nobody who may see the rows", r.Table)
		}
		for _, name := range slices.Concat(r.Columns, r.People, r.Groups) {
			if !tableName.MatchString(name) {
				return nil, fmt.Errorf("the rule for %s names a column that cannot exist", r.Table)
			}
		}
		for _, name := range r.Roles {
			if !roleName.MatchString(name) {
				return nil, fmt.Errorf("the rule for %s names a role that cannot exist", r.Table)
			}
		}
		out[r.Table] = r
	}
	return out, nil
}

var roleName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.\-]{0,99}$`)

// table is a table to copy.
type table struct {
	name, from string   // here, and in ServiceNow
	family     []string // it and the tables that extend it
	columns    []column
	rule       *rule
	audited    bool                // ServiceNow notes every delete
	bodies     map[string][]column // articles: the text columns of each kind of article
}

type column struct {
	name, label, kind string
	leads             string // the table that a reference leads to
	shown             bool   // what ServiceNow shows differs from the value
}

func (t *table) ask() ask { return ask{table: t.from} }

// mark changes when rows that were copied before must not stay as they are.
func (t *table) mark() string {
	if t.rule == nil {
		return "all"
	}
	h := fnv.New64a()
	fmt.Fprint(h, t.rule.Columns)
	return fmt.Sprintf("%x", h.Sum64())
}

// who changes when the rights of all rows have to be worked out again.
func (t *table) who() string { raw, _ := json.Marshal(t.rule); return string(raw) }

// prepare reads which columns the chosen tables have.
func (g *source) prepare(ctx context.Context) ([]*table, error) {
	above, names := map[string]string{}, map[string]string{} // by the ID of a table
	err := g.rows(ctx, ask{table: "sys_db_object", fields: []string{"name", "super_class"}, need: []string{"name"}, size: 5000}, "", func(list []record) error {
		for _, r := range list {
			names[r.id()], above[r.id()] = r.get("name"), r.get("super_class")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	chains, families := map[string][]string{}, map[string][]string{}
	for id, name := range names {
		for at, n := id, 0; at != "" && names[at] != "" && n < 20; at, n = above[at], n+1 {
			chains[name] = append(chains[name], names[at])
			families[names[at]] = append(families[names[at]], name)
		}
	}
	var out []*table
	if g.articles {
		out = append(out, &table{name: articlesTable, from: knowledge, bodies: map[string][]column{}})
	}
	for _, n := range g.names {
		out = append(out, &table{name: n, from: n, rule: g.rules[n]})
	}
	for _, t := range out {
		if t.family = families[t.from]; len(t.family) == 0 {
			return nil, connect.Fatal(fmt.Errorf("ServiceNow has no table %s, or this login may not see it", t.from))
		}
		slices.Sort(t.family)
		if err := g.columns(ctx, t, chains); err != nil {
			return nil, err
		}
	}
	g.chains = chains
	added, err := g.probeAll(ctx)
	g.added = added
	return out, err
}

// probeAll tries every column whose emptiness would let more people read something. It
// returns the conditions that the customer added to user criteria.
func (g *source) probeAll(ctx context.Context) ([]string, error) {
	var added []string
	matter := map[string][]string{}
	if g.articles {
		matter[knowledge] = []string{"can_read_user_criteria", "cannot_read_user_criteria", "roles", "sys_domain"}
		matter[criteria.table] = append([]string{"sys_domain", "sys_class_name"}, usualFields...)
		matter[bases.table] = []string{"sys_domain"}
	}
	for name := range g.rules {
		matter[name] = []string{"sys_domain"}
	}
	for table, names := range matter {
		own, _, err := g.dictionary(ctx, g.chains[table])
		if err != nil {
			return nil, err
		}
		there := []string{} // a condition on a column that does not exist would be left out
		for _, c := range slices.Concat(slices.Collect(maps.Values(own))...) {
			if custom(c.name) && table == criteria.table {
				added = append(added, c.name)
			} else if slices.Contains(names, c.name) {
				there = append(there, c.name)
			}
		}
		if table == criteria.table {
			there = append(there, added...)
		}
		if err := g.probe(ctx, table, there); err != nil {
			return nil, err
		}
	}
	return added, nil
}

func custom(name string) bool { return strings.HasPrefix(name, "u_") || strings.HasPrefix(name, "x_") }

var (
	journals = []string{"journal", "journal_input", "journal_list"} // their text comes only as it is shown
	secrets  = []string{"password", "password2", "glide_encrypted"}
	written  = []string{"html", "translated_html", "wiki_text", "string", "string_full_utf8", "translated_text"}
)

func (g *source) columns(ctx context.Context, t *table, chains map[string][]string) error {
	own, audited, err := g.dictionary(ctx, slices.Concat(chains[t.from], t.family))
	if err != nil {
		return err
	}
	return t.fill(own, audited, chains)
}

// dictionary reads the columns of tables, and which tables note their deletes.
func (g *source) dictionary(ctx context.Context, names []string) (map[string][]column, map[string]bool, error) {
	own, audited := map[string][]column{}, map[string]bool{}
	fields := []string{"name", "element", "column_label", "internal_type", "reference", "choice", "audit"}
	for part := range slices.Chunk(slices.Compact(slices.Sorted(slices.Values(names))), 50) {
		a := ask{table: "sys_dictionary", query: in("name", part), fields: fields, need: []string{"name", "element", "internal_type", "audit"}}
		err := g.rows(ctx, a, "", func(list []record) error {
			for _, r := range list {
				if r.get("internal_type") == "collection" { // the entry for the table itself
					audited[r.get("name")] = r.get("audit") == "true"
				} else if e := r.get("element"); e != "" {
					c := column{name: e, label: r.get("column_label"), kind: r.get("internal_type"), leads: r.get("reference")}
					choice := r.get("choice")
					c.shown = slices.Contains([]string{"reference", "glide_list", "document_id", "domain_id"}, c.kind) || choice != "" && choice != "0"
					own[r.get("name")] = append(own[r.get("name")], c)
				}
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return own, audited, nil
}

// fill sorts out which columns are of use.
func (t *table) fill(own map[string][]column, audited map[string]bool, chains map[string][]string) error {
	t.audited = !slices.ContainsFunc(t.family, func(n string) bool { return !audited[n] })
	if t.bodies != nil {
		for name, list := range own {
			for _, c := range list {
				if name != knowledge && slices.Contains(written, c.kind) && slices.Contains(t.family, name) {
					t.bodies[name] = append(t.bodies[name], c)
				}
			}
			slices.SortFunc(t.bodies[name], func(a, b column) int { return strings.Compare(a.name, b.name) })
		}
		return nil
	}
	known := map[string]column{}
	for _, name := range chains[t.from] {
		for _, c := range own[name] {
			if _, twice := known[c.name]; !twice && !slices.Contains(secrets, c.kind) {
				known[c.name] = c
			}
		}
	}
	for _, need := range []string{"sys_id", "sys_updated_on"} {
		if known[need].name == "" {
			return connect.Fatal(fmt.Errorf("the table %s has no column %s, so its changes cannot be followed", t.from, need))
		}
	}
	return t.choose(known, chains)
}

// choose takes the columns that the rule names, or all, and checks where the others lead.
func (t *table) choose(known map[string]column, chains map[string][]string) error {
	for _, c := range known {
		if c.name != "sys_id" && (t.rule == nil || slices.Contains(t.rule.Columns, c.name)) {
			t.columns = append(t.columns, c)
		}
	}
	slices.SortFunc(t.columns, func(a, b column) int { return strings.Compare(a.name, b.name) })
	if t.rule == nil {
		return nil
	}
	for _, name := range t.rule.Columns {
		if known[name].name == "" {
			return connect.Fatal(fmt.Errorf("the table %s has no column %s that can be copied", t.from, name))
		}
	}
	for to, names := range map[string][]string{"sys_user": t.rule.People, "sys_user_group": t.rule.Groups} {
		for _, name := range names {
			if !slices.Contains(chains[known[name].leads], to) {
				return connect.Fatal(fmt.Errorf("the rule for %s cannot use the column %s: it does not lead to %s", t.from, name, to))
			}
		}
	}
	return nil
}

func col(name, kind string) connect.Column {
	return connect.Column{Name: name, Type: kind, Nullable: true}
}

func (t *table) layout() connect.Table {
	key := connect.Column{Name: "sys_id", Type: connect.String}
	if t.name == articlesTable {
		return connect.Table{Schema: schema, Name: articlesTable, Keys: []string{"sys_id"}, Columns: []connect.Column{key,
			col("number", connect.String), col("title", connect.String), col("url", connect.String), col("knowledge_base_id", connect.String),
			col("knowledge_base", connect.String), col("category", connect.String), col("state", connect.String), col("language", connect.String),
			col("version", connect.String), col("kind", connect.String), col("author_id", connect.String), col("author", connect.String),
			col("published", connect.Date), col("valid_to", connect.Date), col("created_at", connect.Timestamptz), col("changed_at", connect.Timestamptz),
			col("text", connect.String), {Name: "text_state", Type: connect.String}, col("text_note", connect.String)}}
	}
	out := connect.Table{Schema: schema, Name: t.name, Keys: []string{"sys_id"}, Columns: []connect.Column{key}}
	for _, c := range t.columns {
		kind := connect.String
		switch c.kind {
		case "boolean":
			kind = connect.Boolean
		case "integer", "int", "long", "longint":
			kind = connect.Long
		case "decimal", "float", "percent_complete":
			kind = connect.Double
		case "glide_date":
			kind = connect.Date
		case "glide_date_time", "datetime", "due_date":
			kind = connect.Timestamptz
		}
		if out.Columns = append(out.Columns, col(c.name, kind)); c.shown {
			out.Columns = append(out.Columns, col("dv_"+c.name, connect.String)) // the name that ServiceNow's own ODBC driver uses
		}
	}
	return out
}

func (t *table) row(r record) map[string]any {
	out := map[string]any{"sys_id": r.id()}
	for _, c := range t.columns {
		value := r[c.name].Value
		if slices.Contains(journals, c.kind) {
			value = r[c.name].Display
		}
		if out[c.name] = appkit.Text(value); c.shown {
			out["dv_"+c.name] = appkit.Text(r[c.name].Display)
		}
	}
	return out
}

// fields lists the columns to ask for. Nil means all.
func (t *table) fields(content bool) []string {
	if t.name == articlesTable {
		if content {
			return append(slices.Clone(rightsOfArticle), partsOfArticle...)
		}
		return rightsOfArticle
	}
	if t.rule == nil && content {
		return nil
	}
	out := []string{"sys_updated_on", "sys_mod_count", "sys_domain"}
	if t.rule != nil {
		out = slices.Concat(out, t.rule.People, t.rule.Groups)
		if content {
			out = append(out, t.rule.Columns...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// access is who may see a row of a table, by the customer's rule.
func (t *table) access(g *source, r record) appkit.Access {
	if t.rule == nil {
		return appkit.Hidden(noRule)
	}
	if foreign(r) {
		return appkit.Hidden(otherDomain)
	}
	a := appkit.Access{State: appkit.Partly, Note: ownRule}
	for kind, columns := range map[string][]string{"user": t.rule.People, "group": t.rule.Groups} {
		for _, c := range columns {
			if _, ok := r[c]; !ok {
				return appkit.Hidden("a column that the rule for this table needs could not be read")
			}
			for _, id := range r.list(c) {
				a.Readers = append(a.Readers, g.name(kind, id))
			}
		}
	}
	for _, role := range t.rule.Roles {
		a.Readers = append(a.Readers, g.name("role", role))
	}
	return a
}

const otherDomain = "this belongs to a domain of its own. Which people belong to it cannot be worked out"

// foreign says whether something is kept inside one domain. Only what is global is open to the
// people of every domain.
// https://www.servicenow.com/docs/r/servicenow-platform/knowledge-management/domain-separation-knowledge.html
func foreign(r record) bool { d := r.get("sys_domain"); return d != "" && d != "global" }
