package servicenow

import (
	"context"
	"dcraft/platform/internal/connect/doctext"
	"errors"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

var everything = []string{"access", "principals", articlesTable, filesTable}

func (s *site) allow(base, criterion string) {
	s.link("kb_uc_can_read_mtom", "kb_knowledge_base", base, "user_criteria", criterion)
}

func (s *site) forbid(base, criterion string) {
	s.link("kb_uc_cannot_read_mtom", "kb_knowledge_base", base, "user_criteria", criterion)
}

func (s *site) open(value string) {
	s.put("sys_properties", "p", M{"name": "glide.knowman.block_access_with_no_user_criteria", "value": value})
}

func TestWhoReadsKnowledge(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.criterion("everybody", M{"user": "ann,bob,cat,dan,eve"})
	s.criterion("ann", M{"user": "ann"})
	s.criterion("group", M{"group": "g"})
	s.criterion("itil", M{"role": "r_itil"})
	s.criterion("elevated", M{"role": "r_power"})
	s.criterion("script", M{"advanced": "true", "script": "answer = true", "user": "bob"})
	s.criterion("scriptand", M{"advanced": "true", "script": "answer = true", "user": "bob", "match_all": "true"})
	s.criterion("both", M{"user": "ann,cat", "role": "r_itil", "match_all": "true"})
	s.criterion("added", M{"user": "ann,cat", "u_title": "x", "match_all": "true"})
	s.criterion("off", M{"user": "ann,cat", "active": "false"})
	s.criterion("empty", nil)
	for id, set := range map[string]struct{ can, cannot string }{
		"open": {}, "group": {can: "group"}, "itil": {can: "itil"}, "elevated": {can: "elevated"}, "script": {can: "script"}, "scriptand": {can: "scriptand"},
		"both": {can: "both"}, "added": {can: "added"}, "off": {can: "off"}, "empty": {can: "empty"}, "lost": {can: "no such criterion"},
		"beats": {can: "everybody", cannot: "ann"}, "not group": {can: "everybody", cannot: "group"}, "not elevated": {can: "everybody", cannot: "elevated"},
		"not script": {can: "everybody", cannot: "scriptand"}, "not lost": {can: "everybody", cannot: "no such criterion"}, "not empty": {can: "everybody", cannot: "empty"},
		"only cannot": {cannot: "ann"},
	} {
		s.base(id, nil)
		s.article("in "+id, id, nil)
		if set.can != "" {
			s.allow(id, set.can)
		}
		if set.cannot != "" {
			s.forbid(id, set.cannot)
		}
	}
	s.base("mine", M{"owner": "bob", "kb_managers": "cat,ann"})
	s.allow("mine", "empty")
	s.forbid("mine", "ann")
	s.article("in mine", "mine", nil)
	s.base("writers", nil)
	s.allow("writers", "ann")
	s.link("kb_uc_can_contribute_mtom", "kb_knowledge_base", "writers", "user_criteria", "everybody")
	s.link("kb_uc_cannot_contribute_mtom", "kb_knowledge_base", "writers", "user_criteria", "itil")
	s.article("in writers", "writers", nil)
	s.base("switched off", M{"active": "false"})
	s.article("in switched off", "switched off", nil)
	s.base("domain", M{"sys_domain": "acme"})
	s.article("in domain", "domain", nil)

	s.article("ann only", "open", M{"can_read_user_criteria": "ann"})
	s.article("narrower base", "beats", M{"can_read_user_criteria": "ann"}) // the base keeps ann out
	s.article("not ann", "open", M{"cannot_read_user_criteria": "ann"})
	s.article("roles", "open", M{"roles": "itil,unheard"})
	s.article("no such role", "open", M{"roles": "unheard"})
	s.article("roles and", "open", M{"roles": "itil", "can_read_user_criteria": "ann"})
	s.article("secret script", "open", M{"cannot_read_user_criteria": "scriptand"})
	s.article("draft", "open", M{"workflow_state": "draft"})
	s.article("retired", "open", M{"workflow_state": "retired"})
	s.article("expired", "open", M{"valid_to": time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)})
	s.article("no date", "open", M{"valid_to": ""})
	s.article("other domain", "open", M{"sys_domain": "acme"})
	s.article("no base", "", nil)

	f, g := apptest.New(t, schema, everything...), s.source(nil)
	if err := g.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	run(f, g, func() bool {
		return who(f, articlesTable, "roles") == "cat" && f.Len(articlesTable) == len(s.tables[knowledge])
	})
	expect(t, f, articlesTable, map[string]string{
		"in open": "ann bob cat", "in group": "ann", "in itil": "cat", "in elevated": "", "in script": "bob", "in scriptand": "", "in both": "cat", "in added": "",
		"in off": "", "in empty": "", "in lost": "", "in beats": "bob cat", "in not group": "cat", "in not elevated": "ann bob",
		"in not script": "ann cat", // a script and the person bob: at most bob
		"in not lost":   "", "in not empty": "", "in only cannot": "bob cat", "in mine": "bob cat", "in writers": "ann bob", "in switched off": "", "in domain": "",
		"ann only": "ann", "narrower base": "", "not ann": "bob cat", "roles": "cat", "no such role": "", "roles and": "", "secret script": "ann cat",
		"draft": "", "retired": "", "expired": "", "no date": "", "other domain": "", "no base": ""})
	row := f.Row(articlesTable, "ann only")
	if row["text"] != "Text of ann only" || row["title"] != "About ann only" || row["author"] != "shown ann" || row["author_id"] != "ann" ||
		!strings.HasSuffix(row["url"].(string), "/kb_view.do?sys_kb_id=ann+only") {
		t.Errorf("a wrong row: %v", row)
	}
}

func TestNobodyNamed(t *testing.T) {
	for value, want := range map[string]string{"": "", "true": "", "false": "ann bob cat"} {
		s := newSite(t)
		s.base("b", nil)
		s.article("a", "b", nil)
		if value != "" {
			s.open(value)
		}
		f := apptest.New(t, schema, everything...)
		run(f, s.source(nil), func() bool { return f.Row("access", articlesTable, "a") != nil && f.Len("principals") > 3 })
		expect(t, f, articlesTable, map[string]string{"a": want})
	}
	s := newSite(t) // the login may not read the property
	s.base("b", nil)
	s.article("a", "b", nil)
	s.open("false")
	s.hidden["sys_properties/p"] = true
	f, g := apptest.New(t, schema, everything...), s.source(nil)
	if err := g.Check(context.Background()); err != nil {
		t.Error(err)
	}
	run(f, g, func() bool { return f.Row("access", articlesTable, "a") != nil && f.Len("principals") > 3 })
	expect(t, f, articlesTable, map[string]string{"a": ""})
}

func TestRightsThatAreTaken(t *testing.T) {
	s := newSite(t)
	s.criterion("c", M{"group": "g", "user": "cat"})
	s.base("b", nil)
	s.allow("b", "c")
	s.article("a", "b", nil)
	s.article("z", "b", nil)
	s.file("f", "a", "inside")
	f, g := apptest.New(t, schema, everything...), s.source(nil)
	step := 0
	steps := []struct {
		do        func()
		table, id string
		want      string
	}{
		{func() {}, filesTable, "f", "ann cat"},
		{func() { s.remove("sys_user_grmember", "g-ann") }, articlesTable, "a", "cat"},
		{func() { s.link("sys_user_grmember", "group", "g", "user", "bob") }, filesTable, "f", "bob cat"},
		{func() { s.criterion("c", M{"group": "g"}) }, articlesTable, "a", "bob"},
		{func() { s.put("sys_user", "bob", M{"active": "false"}) }, articlesTable, "a", ""},
		{func() { s.put("sys_user", "bob", M{"active": "true"}) }, articlesTable, "a", "bob"},
		{func() { s.put("sys_user_group", "g", M{"active": "false"}) }, articlesTable, "a", ""},
		{func() { s.put("sys_user_group", "g", M{"active": "true"}) }, articlesTable, "a", "bob"},
		{func() { s.put(knowledge, "a", M{"display_attachments": "false"}) }, filesTable, "f", ""},
		{func() { s.put(knowledge, "a", M{"display_attachments": "true"}) }, filesTable, "f", "bob"},
		{func() { s.criterion("d", M{"user": "bob"}); s.put(knowledge, "a", M{"cannot_read_user_criteria": "d"}) }, filesTable, "f", ""},
		{func() { s.put(knowledge, "a", M{"cannot_read_user_criteria": ""}) }, filesTable, "f", "bob"},
		{func() { s.put(knowledge, "a", M{"workflow_state": "retired"}) }, filesTable, "f", ""},
		{func() { s.forbid("b", "d") }, articlesTable, "z", ""},
	}
	run(f, g, func() bool {
		if now := steps[step]; sees(f, now.table, now.id, now.want)() {
			if step++; step == len(steps) {
				return true
			}
			steps[step].do()
		}
		return false
	})
}

// An article can become invalid, or be changed without a new time, with nobody saying so.
func TestSilentChanges(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	for _, id := range []string{"a", "z"} {
		s.article(id, "b", M{"sys_updated_on": "2026-01-01 00:00:00"})
	}
	f, g := apptest.New(t, schema, everything...), s.source(nil)
	g.compare = 30 * time.Millisecond
	run(f, g, sees(f, articlesTable, "a", "ann bob cat"))
	s.put(knowledge, "a", M{"valid_to": "2026-01-01", "sys_updated_on": "2026-01-01 00:00:00"})
	run(f, g, sees(f, articlesTable, "a", ""))
	expect(t, f, articlesTable, map[string]string{"z": "ann bob cat"})
}

func TestDeletesAndRestart(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	for _, id := range []string{"a", "c", "d", "e"} {
		s.article(id, "b", nil)
		s.file("f"+id, id, "file of "+id)
	}
	s.file("alone", "no such article", "nothing")
	f, g := apptest.New(t, schema, everything...), s.source(nil)
	stopped := func() bool {
		return f.Len(articlesTable) == 4 && f.Len(filesTable) == 4 && strings.Contains(f.Dump(), "file of e")
	}
	run(f, g, stopped)

	run(f, g, func() bool { // while it runs, and one is new at the same time
		if f.Len(articlesTable) == 4 && f.Row(articlesTable, "a") != nil {
			s.article("n", "b", nil)
			s.remove(knowledge, "a")
			s.remove(attached, "fa")
			s.remove(attached, "fc")
		}
		return f.Row(articlesTable, "a") == nil && f.Row("access", articlesTable, "a") == nil && f.Row(filesTable, "fa") == nil &&
			f.Row(filesTable, "fc") == nil && f.Row("access", filesTable, "fc") == nil && f.Row(articlesTable, "n") != nil
	})
	// While it does not run: a delete, a change, a new one and a lost right.
	s.remove(knowledge, "d")
	s.remove(attached, "fd")
	s.put(knowledge, "c", M{"short_description": "new title"})
	s.article("m", "b", nil)
	s.file("fm", "m", "file of m")
	s.put(knowledge, "e", M{"workflow_state": "retired"})
	run(f, s.source(nil), func() bool {
		return f.Row(articlesTable, "d") == nil && f.Row(filesTable, "fd") == nil && f.Row(articlesTable, "c")["title"] == "new title" &&
			f.Row(filesTable, "fm")["text"] == "file of m" && who(f, articlesTable, "e") == "" && who(f, filesTable, "fe") == ""
	})
	if f.Row(filesTable, "fe") == nil {
		t.Error("the file of a retired article is still there, only for nobody")
	}
}

func TestBrokenDownload(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	s.article("a", "b", nil)
	s.file("f", "a", "inside")
	s.fail["f"] = true
	f, g := apptest.New(t, schema, everything...), s.source(nil)
	g.compare = 20 * time.Millisecond
	run(f, g, func() bool {
		if row := f.Row(filesTable, "f"); row != nil && row["text_state"] == "failed" {
			s.do(func() { s.fail["f"] = false })
		}
		return f.Row(filesTable, "f")["text"] == "inside"
	})
}

func TestTemplatesAndWiki(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	s.article("w", "b", M{"article_type": "wiki", "text": "old", "wiki": "wiki words"})
	s.article("t", "b", nil)
	s.do(func() {
		one := s.tables[knowledge]["t"]
		delete(s.tables[knowledge], "t")
		one["sys_class_name"], one["text"], one["kb_answer"] = "kb_template_faq", "", "<b>forty</b> two"
		s.tables["kb_template_faq"]["t"] = one
	})
	f := apptest.New(t, schema, everything...)
	run(f, s.source(nil), func() bool { return f.Len(articlesTable) == 2 })
	if got := f.Row(articlesTable, "w")["text"]; got != "wiki words" {
		t.Errorf("wiki: %q", got)
	}
	if got, _ := f.Row(articlesTable, "t")["text"].(string); !strings.Contains(got, "Label kb_answer") || !strings.Contains(got, "forty two") {
		t.Errorf("template: %q", got)
	}
}

// What the login may not read must stop the source, not look like a condition that is not there.
func TestWhatIsHeldBack(t *testing.T) {
	for name, hide := range map[string]func(*site){
		"an article":             func(s *site) { s.hidden[knowledge+"/a"] = true },
		"a person":               func(s *site) { s.hidden["sys_user/bob"] = true },
		"a member":               func(s *site) { s.hidden["sys_user_grmember/g-ann"] = true },
		"a cannot read":          func(s *site) { s.hidden["kb_uc_cannot_read_mtom/b-c"] = true },
		"a criterion":            func(s *site) { s.hidden["user_criteria/c"] = true },
		"a column of criteria":   func(s *site) { s.missing["user_criteria/group"] = true },
		"an empty column":        func(s *site) { s.blank["user_criteria/group"] = true },
		"conditions of articles": func(s *site) { s.blank[knowledge+"/cannot_read_user_criteria"] = true },
		"a table":                func(s *site) { delete(s.tables, "kb_uc_can_contribute_mtom") },
	} {
		s := newSite(t)
		s.open("false")
		s.criterion("c", M{"group": "g"})
		s.base("b", nil)
		s.forbid("b", "c")
		s.article("a", "b", M{"cannot_read_user_criteria": "c"})
		hide(s)
		f, g := apptest.New(t, schema, everything...), s.source(nil)
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		err := g.read(ctx, f)
		late := ctx.Err() != nil
		stop()
		if err == nil || late {
			t.Errorf("%s: %v", name, err)
		}
		if who(f, articlesTable, "a") != "" {
			t.Errorf("%s: somebody sees the article", name)
		}
		if name != "a member" && g.Check(context.Background()) == nil { // the check reads large tables only in part
			t.Errorf("%s: the check says that all is well", name)
		}
	}
	// A column with rights that is left out only from articles hides each of them.
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	s.article("a", "b", nil)
	s.missing[knowledge+"/roles"] = true
	f := apptest.New(t, schema, everything...)
	run(f, s.source(nil), func() bool { return f.Row("access", articlesTable, "a") != nil })
	expect(t, f, articlesTable, map[string]string{"a": ""})
}

func TestPages(t *testing.T) {
	s := newSite(t)
	for _, id := range strings.Split("abcdefghijklm", "") {
		s.put("task", id, M{"short_description": id})
	}
	g := s.source(connect.Settings{"knowledge": false, "tables": "incident"})
	read := func(size int) (string, error) {
		got := ""
		err := g.rows(context.Background(), ask{table: "task", size: size}, "", func(list []record) error {
			for _, r := range list {
				got += r.id()
			}
			return nil
		})
		return got, err
	}
	for _, size := range []int{1, 3, 13, 100} {
		if got, err := read(size); err != nil || got != "abcdefghijklm" {
			t.Errorf("pages of %d: %s %v", size, got, err)
		}
	}
	s.slow = 2 // smaller pages are asked for
	if got, err := read(100); err != nil || got != "abcdefghijklm" {
		t.Errorf("slow: %s %v", got, err)
	}
	s.slow, s.hidden["task/d"] = 0, true
	for _, size := range []int{1, 3, 100} {
		if _, err := read(size); !errors.Is(err, errHeld) {
			t.Errorf("a hidden row went unnoticed with pages of %d: %v", size, err)
		}
	}
}

func TestSettings(t *testing.T) {
	apptest.Local(t)
	for name, set := range map[string]connect.Settings{
		"nothing":        {"knowledge": false},
		"no password":    {"password": ""},
		"no client":      {"auth": "oauth"},
		"articles twice": {"tables": "kb_knowledge"},
		"odd name":       {"tables": "incident^active=true"},
		"our own name":   {"tables": "access"},
		"no JSON":        {"tables": "incident", "rules": "incident: all"},
		"unknown table":  {"tables": "incident", "rules": `[{"table":"problem","columns":["number"],"roles":["itil"]}]`},
		"no columns":     {"tables": "incident", "rules": `[{"table":"incident","roles":["itil"]}]`},
		"nobody":         {"tables": "incident", "rules": `[{"table":"incident","columns":["number"]}]`},
		"a typing error": {"tables": "incident", "rules": `[{"table":"incident","columns":["number"],"role":["itil"]}]`},
	} {
		all := connect.Settings{"url": "https://127.0.0.1", "username": "u", "password": "pw"}
		for k, v := range set {
			all[k] = v
		}
		if src, err := open(context.Background(), all); err == nil || src != nil {
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), "pw") {
			t.Errorf("%s: the password is in the error", name)
		}
	}
}

func TestOAuth(t *testing.T) {
	s := newSite(t)
	s.auth = "Bearer tok"
	g := s.source(connect.Settings{"auth": "oauth", "client_id": "app", "client_secret": "secret"})
	if err := g.Check(context.Background()); err != nil {
		t.Error(err)
	}
	s.auth = "Bearer other"
	if err := g.Check(context.Background()); appkit.Status(err) != 401 {
		t.Errorf("a refused login: %v", err)
	}
}

// A service for pictures is named later, and does not answer at first.
func TestPhotoWithAService(t *testing.T) {
	s := newSite(t)
	s.open("false")
	s.base("b", nil)
	s.article("a", "b", nil)
	s.file("f", "a", "inside")
	s.put(attached, "f", M{"table_name": knowledge, "table_sys_id": "a", "file_name": "f.png", "content_type": "image/png", "size_bytes": "6"})
	f, g := apptest.New(t, schema, everything...), s.source(nil)
	g.compare = 20 * time.Millisecond
	run(f, g, func() bool { return f.Row(filesTable, "f")["text_state"] == doctext.NoText })
	works := false
	with := func(ctx context.Context) error {
		return g.read(doctext.With(ctx, &doctext.Helpers{Mark: "m", PictureBy: "the service", Picture: func(_ context.Context, data []byte, _ string) (string, error) {
			if !works {
				return "", errors.New("it is down")
			}
			return "seen " + string(data), nil
		}}), f)
	}
	counted := func() int {
		var st state
		if _, err := f.State(&st); err != nil {
			t.Fatal(err)
		}
		return st.Texts[doctext.ServiceFailed]
	}
	f.Run(with, func() bool { return f.Row(filesTable, "f")["text_state"] == doctext.ServiceFailed && counted() == 1 })
	works = true
	f.Run(with, func() bool { return f.Row(filesTable, "f")["text"] == "seen inside" && counted() == 0 })
}
