package servicenow

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = map[string]string

// site answers like the Table API: the limit is taken before the rows that the login may not read
// are removed, the count knows no rights, and what is unknown in a question is an error here,
// because the real one would leave it out without a word.
type site struct {
	sync.Mutex
	t       *testing.T
	tables  map[string]map[string]M
	hidden  map[string]bool // "table/id": the login may not read the row
	missing map[string]bool // "table/column": the login may not read the column
	blank   map[string]bool // the same, but shown as empty
	slow    int             // answers with more rows break off
	files   map[string]string
	fail    map[string]bool // attachments that cannot be downloaded
	auth    string
	server  *httptest.Server
}

func (s *site) put(table, id string, row M) {
	s.Lock()
	defer s.Unlock()
	if s.tables[table] == nil {
		s.tables[table] = map[string]M{}
	}
	one := M{}
	for k, v := range s.tables[table][id] {
		one[k] = v
	}
	for k, v := range row {
		one[k] = v
	}
	n, _ := strconv.Atoi(one["sys_mod_count"])
	one["sys_id"], one["sys_mod_count"] = id, strconv.Itoa(n+1)
	if row["sys_updated_on"] == "" {
		one["sys_updated_on"] = time.Now().UTC().Format(time.DateTime)
	}
	s.tables[table][id] = one
}

func (s *site) remove(table, id string) {
	s.Lock()
	defer s.Unlock()
	delete(s.tables[table], id)
}

func (s *site) do(work func()) {
	s.Lock()
	defer s.Unlock()
	work()
}

func (s *site) meets(row M, query string) bool {
	for _, c := range strings.Split(query, "^") {
		switch {
		case c == "ORDERBYsys_id" || c == "":
		case strings.HasSuffix(c, "ISNOTEMPTY"):
			if row[strings.TrimSuffix(c, "ISNOTEMPTY")] == "" {
				return false
			}
		case strings.Contains(c, "RELATIVEGT@minute@ago@"):
			column, back, _ := strings.Cut(c, "RELATIVEGT@minute@ago@")
			n, err := strconv.Atoi(back)
			if err != nil {
				s.t.Errorf("a wrong time: %s", c)
			}
			if at, _ := time.Parse(time.DateTime, row[column]); !at.After(time.Now().Add(-time.Duration(n) * time.Minute)) {
				return false
			}
		case strings.HasPrefix(c, "sys_id>"):
			if row["sys_id"] <= c[7:] {
				return false
			}
		case strings.Contains(c, "="):
			if k, v, _ := strings.Cut(c, "="); row[k] != v {
				return false
			}
		case strings.Contains(c, "IN"):
			if k, v, _ := strings.Cut(c, "IN"); !slices.Contains(strings.Split(v, ","), row[k]) {
				return false
			}
		default:
			s.t.Errorf("a condition that ServiceNow does not know: %s", c)
		}
	}
	return true
}

// parents is what sys_db_object says, for questions to a table that others extend.
var parents = map[string]string{"kb_template_faq": knowledge, "incident": "task"}

func (s *site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Lock()
	defer s.Unlock()
	if r.URL.Path == "/oauth_token.do" {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("client_id") != "app" || r.Form.Get("client_secret") != "secret" {
			w.WriteHeader(401)
			return
		}
		apptest.JSON(w, apptest.M{"access_token": "tok", "expires_in": 1799, "token_type": "Bearer"})
		return
	}
	if r.Header.Get("Authorization") != s.auth {
		w.WriteHeader(401)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/api/now/attachment/"); ok {
		id = strings.TrimSuffix(id, "/file")
		if s.fail[id] {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(s.files[id]))
		return
	}
	name, _ := strings.CutPrefix(r.URL.Path, "/api/now/table/")
	rows, ok := s.tables[name]
	if !ok {
		w.WriteHeader(400)
		apptest.JSON(w, apptest.M{"error": apptest.M{"message": "Invalid table " + name}, "status": "failure"})
		return
	}
	all := map[string]M{}
	for id, row := range rows {
		all[id] = row
	}
	for child, above := range parents {
		for id, row := range s.tables[child] {
			if above == name {
				all[id] = row
			}
		}
	}
	q := r.URL.Query()
	var hits []M
	for _, row := range all {
		if s.meets(row, q.Get("sysparm_query")) {
			hits = append(hits, row)
		}
	}
	slices.SortFunc(hits, func(a, b M) int { return strings.Compare(a["sys_id"], b["sys_id"]) })
	if q.Get("sysparm_no_count") != "true" {
		w.Header().Set("X-Total-Count", strconv.Itoa(len(hits)))
	}
	limit, _ := strconv.Atoi(q.Get("sysparm_limit"))
	hits = hits[:min(limit, len(hits))]
	if s.slow > 0 && len(hits) > s.slow {
		apptest.JSON(w, apptest.M{"result": []M{}, "error": apptest.M{"message": "Transaction cancelled: maximum execution time exceeded"}})
		return
	}
	out := []apptest.M{}
	for _, row := range hits {
		if s.hidden[name+"/"+row["sys_id"]] {
			continue
		}
		one := apptest.M{}
		for k, v := range row {
			if fields := q.Get("sysparm_fields"); s.missing[name+"/"+k] || fields != "" && !slices.Contains(strings.Split(fields, ","), k) {
				continue
			}
			if s.blank[name+"/"+k] {
				v = ""
			}
			if one[k] = v; q.Get("sysparm_display_value") == "all" {
				one[k] = apptest.M{"value": v, "display_value": "shown " + v}
			}
		}
		out = append(out, one)
	}
	apptest.JSON(w, apptest.M{"result": out})
}

// member and link give rows between two others.
func (s *site) link(table, a, x, b, y string) { s.put(table, x+"-"+y, M{a: x, b: y}) }

func (s *site) criterion(id string, row M) {
	one := M{"active": "true", "match_all": "false", "advanced": "false", "user": "", "group": "", "role": "", "company": "", "department": "", "location": "", "script": ""}
	for k, v := range row {
		one[k] = v
	}
	s.put("user_criteria", id, one)
}

func (s *site) base(id string, row M) {
	one := M{"title": "Base " + id, "active": "true", "owner": "", "kb_managers": "", "sys_domain": "global"}
	for k, v := range row {
		one[k] = v
	}
	s.put("kb_knowledge_base", id, one)
}

func (s *site) article(id, base string, row M) {
	one := M{"number": "KB" + id, "short_description": "About " + id, "sys_class_name": knowledge, "workflow_state": "published", "active": "true",
		"valid_to": "2100-01-01", "kb_knowledge_base": base, "can_read_user_criteria": "", "cannot_read_user_criteria": "", "roles": "", "sys_domain": "global",
		"display_attachments": "true", "article_type": "text", "text": "<p>Text of " + id + "</p>", "wiki": "", "author": "ann", "sys_created_on": "2026-01-02 03:04:05"}
	for k, v := range row {
		one[k] = v
	}
	s.put(knowledge, id, one)
}

func (s *site) file(id, article, text string) {
	s.do(func() { s.files[id] = text })
	s.put(attached, id, M{"table_name": knowledge, "table_sys_id": article, "file_name": id + ".txt", "content_type": "text/plain", "size_bytes": strconv.Itoa(len(text))})
}

func newSite(t *testing.T) *site {
	apptest.Local(t)
	s := &site{t: t, tables: map[string]map[string]M{}, hidden: map[string]bool{}, missing: map[string]bool{}, blank: map[string]bool{},
		files: map[string]string{}, fail: map[string]bool{}, auth: "Basic cmVhZGVyOnB3"}
	for _, name := range []string{"sys_user", "sys_user_group", "sys_user_role", "sys_user_grmember", "sys_user_has_role", "user_criteria", "kb_knowledge_base",
		"sys_properties", "kb_uc_can_read_mtom", "kb_uc_cannot_read_mtom", "kb_uc_can_contribute_mtom", "kb_uc_cannot_contribute_mtom", knowledge,
		"kb_template_faq", attached, "task", "incident", "sys_audit_delete"} {
		s.tables[name] = map[string]M{}
		s.put("sys_db_object", "o_"+name, M{"name": name, "super_class": map[bool]string{true: "o_" + parents[name]}[parents[name] != ""]})
		s.put("sys_dictionary", name, M{"name": name, "element": "", "internal_type": "collection", "audit": "false", "column_label": "", "reference": "", "choice": "0"})
	}
	column := func(table, name, kind, to string) {
		s.put("sys_dictionary", table+"."+name, M{"name": table, "element": name, "internal_type": kind, "reference": to, "column_label": "Label " + name, "audit": "false", "choice": "0"})
	}
	for _, c := range []string{"can_read_user_criteria", "cannot_read_user_criteria", "roles", "sys_domain", "text"} {
		column(knowledge, c, "string", "")
	}
	for _, c := range []string{"user", "group", "role", "company", "department", "location"} {
		column("user_criteria", c, "glide_list", "")
	}
	column("kb_knowledge_base", "sys_domain", "domain_id", "")
	column("kb_template_faq", "kb_answer", "html", "")
	column("task", "sys_id", "GUID", "")
	column("task", "sys_updated_on", "glide_date_time", "")
	column("task", "short_description", "string", "")
	column("task", "work_notes", "journal_input", "")
	column("task", "active", "boolean", "")
	column("task", "sys_domain", "domain_id", "")
	column("task", "assigned_to", "reference", "sys_user")
	column("task", "assignment_group", "reference", "sys_user_group")
	column("incident", "caller_id", "reference", "sys_user")
	column("incident", "secret", "password2", "")
	for _, u := range []string{"ann", "bob", "cat", "dan", "eve", "out"} {
		s.put("sys_user", u, M{"name": u, "email": strings.ToUpper(u) + "@x.com", "active": strconv.FormatBool(u != "eve"), "locked_out": strconv.FormatBool(u == "dan"),
			"company": "", "department": "", "location": ""})
	}
	for _, g := range []string{"g", "inner"} {
		s.put("sys_user_group", g, M{"name": "Group " + g, "active": "true", "parent": map[bool]string{true: "g"}[g == "inner"]})
	}
	for _, r := range []string{"itil", "power", "snc_external"} {
		s.put("sys_user_role", "r_"+r, M{"name": r, "elevated_privilege": strconv.FormatBool(r == "power")})
	}
	s.link("sys_user_grmember", "group", "g", "user", "ann")
	s.link("sys_user_grmember", "group", "inner", "user", "bob")
	s.role("itil", "cat")
	s.role("power", "cat")
	s.role("snc_external", "out")
	return s
}

func (s *site) role(role, user string) {
	s.put("sys_user_has_role", role+"-"+user, M{"role": "r_" + role, "user": user, "state": "active"})
}

func (s *site) source(extra connect.Settings) *source {
	if s.server == nil {
		s.server = httptest.NewServer(s)
		s.t.Cleanup(s.server.Close)
	}
	set := connect.Settings{"url": s.server.URL, "username": "reader", "password": "pw"}
	for k, v := range extra {
		set[k] = v
	}
	g, err := newSource(set)
	if err != nil {
		s.t.Fatal(err)
	}
	fast := appkit.NewClient("ServiceNow", 5000)
	fast.Sign, fast.Refused = g.c.Sign, g.c.Refused
	g.c, g.poll, g.people, g.compare = fast, 15*time.Millisecond, 15*time.Millisecond, time.Hour
	return g
}

func run(f *apptest.Feed, g *source, until func() bool) {
	f.Run(func(ctx context.Context) error { return g.read(ctx, f) }, until)
}

// who lists the people that see an item.
func who(f *apptest.Feed, table, id string) string {
	out := ""
	for _, u := range []string{"ann", "bob", "cat", "dan", "eve", "out"} {
		if f.Sees(u+"@x.com", table, id) {
			out += u + " "
		}
	}
	return strings.TrimSpace(out)
}

// sees waits until the people that see an item are these, and stay these.
func sees(f *apptest.Feed, table, id, want string) func() bool {
	return func() bool { return f.Row("access", table, id) != nil && who(f, table, id) == want }
}

func expect(t *testing.T, f *apptest.Feed, table string, want map[string]string) {
	t.Helper()
	for id, people := range want {
		if got := who(f, table, id); got != people {
			t.Errorf("%s %s: seen by %q instead of %q, %v", table, id, got, people, fmt.Sprint(f.Row("access", table, id)))
		}
	}
}
