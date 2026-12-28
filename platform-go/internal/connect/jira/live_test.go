package jira

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

// until waits for something while the source runs.
func until(t *testing.T, what string, f *apptest.Feed, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(6 * time.Second); !ok(); time.Sleep(3 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: it did not happen in time\n%s", what, f.Dump())
		}
	}
}

// running starts a source and returns how to stop it.
func running(t *testing.T, g *source, f appkit.Feed) func() {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		err := g.read(ctx, f)
		if ctx.Err() == nil {
			t.Errorf("the source stopped: %v", err)
		}
		done <- err
	}()
	return func() { stop(); <-done }
}

// block keeps questions waiting that have this text, until release is called.
func (s *site) block(part string) (reached chan struct{}, release func()) {
	reached, gate, once := make(chan struct{}), make(chan struct{}), false
	s.Lock()
	defer s.Unlock()
	s.hold = func(question string) func() {
		if !strings.Contains(question, part) {
			return nil
		}
		if !once {
			once = true
			close(reached)
		}
		return func() { <-gate }
	}
	return reached, func() { s.Lock(); s.hold = nil; s.Unlock(); close(gate) }
}

func (s *site) change(what func()) { s.Lock(); defer s.Unlock(); what() }

func (s *site) fields(id string) M { return s.issues[id]["fields"].(M) }

func small() *site {
	notes := M{"comments": []M{{"id": "900"}}, "total": 1}
	return &site{order: []string{"100", "101", "200"}, group: []string{"ann", "bob", "cat"}, browse: []M{{"type": "applicationRole"}},
		level: []M{{"type": "user", "user": M{"accountId": "ann"}}, {"type": "reporter"}}, issues: map[string]M{
			"100": one("100", "1", M{"reporter": M{"accountId": "cat"}, "comment": notes}),
			"101": one("101", "1", M{"security": M{"id": "70"}, "reporter": M{"accountId": "bob"}}),
			"200": one("200", "2", M{"reporter": M{"accountId": "cat"}, "issuerestriction": M{"issuerestrictions": M{}}}),
		}}
}

func everything(t *testing.T) *apptest.Feed {
	return apptest.New(t, schema, "issues", "comments", "access", "principals")
}

func TestMemberIsRemovedDuringLongContent(t *testing.T) {
	apptest.Local(t)
	s, f := small(), everything(t)
	g, end := s.source(t, nil)
	defer end()
	defer running(t, g, f)()
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded && f.Sees("bob@x.com", "issues", "100") })

	reached, release := s.block("issue/bulkfetch")
	defer release()
	s.change(func() {
		s.issues["100"]["fresh"], s.fields("100")["summary"], s.fields("100")["updated"] = true, "new", "2026-02-01T10:00:00.000+0100"
	})
	<-reached // the content of the changed issue does not come
	s.change(func() { s.group = []string{"ann", "cat"} })
	until(t, "bob leaves the group", f, func() bool { return !f.Sees("bob@x.com", "issues", "100") && !f.Sees("bob@x.com", "comments", "900") })
	if !f.Sees("ann@x.com", "issues", "100") || f.Row("issues", "100")["summary"] == "new" {
		t.Error("ann lost the issue, or the content was not held back")
	}
}

func accessRows(f *apptest.Feed) (n int) {
	for _, op := range f.Ops() {
		if strings.HasPrefix(op, "access ") {
			n++
		}
	}
	return n
}

func TestRulesActWithoutNewRows(t *testing.T) {
	apptest.Local(t)
	s, f := small(), everything(t)
	s.browse = append(s.browse, M{"type": "reporter"})
	g, end := s.source(t, nil)
	defer end()
	defer running(t, g, f)()
	sees := func(u, id string) bool { return f.Sees(u+"@x.com", "issues", id) }
	until(t, "first load", f, func() bool {
		return f.Tables()[0].Loaded && sees("bob", "101") && sees("ann", "101") && !sees("cat", "101")
	})
	rows := accessRows(f)
	s.change(func() { s.level = s.level[:1] })
	until(t, "the reporter leaves the security level", f, func() bool { return !sees("bob", "101") })
	s.change(func() { s.level = []M{{"type": "group", "value": "g"}} })
	until(t, "a group enters the security level", f, func() bool { return sees("cat", "101") })
	if n := accessRows(f); n != rows {
		t.Errorf("%d rows of access were sent for changes that only concern people", n-rows)
	}
	s.change(func() { s.browse = []M{{"type": "reporter"}} })
	until(t, "only reporters may browse", f, func() bool {
		return !sees("ann", "100") && sees("cat", "100") && !sees("ann", "200") && sees("cat", "200") // 200: the project has its own scheme
	})
	s.change(func() { s.browse = []M{{"type": "projectLead"}} })
	until(t, "only the lead may browse", f, func() bool { return sees("ann", "100") && !sees("cat", "100") && !sees("cat", "200") })
}

// Nothing here sets the time of a change, because Jira does not promise it.
func TestSilentChangesAreFound(t *testing.T) {
	apptest.Local(t)
	s, f := small(), everything(t)
	g, end := s.source(t, nil)
	defer end()
	defer running(t, g, f)()
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded && f.Sees("ann@x.com", "issues", "200") })
	limit := func(roles ...M) M { return M{"issuerestrictions": M{"projectrole": roles}} }
	s.change(func() { s.fields("200")["issuerestriction"] = limit(M{"id": "10"}) })
	until(t, "an issue is limited to a role", f, func() bool { return !f.Sees("ann@x.com", "issues", "200") && f.Sees("bob@x.com", "issues", "200") })
	s.change(func() { s.fields("200")["issuerestriction"] = limit(M{"id": "11"}) })
	until(t, "another role", f, func() bool { return !f.Sees("bob@x.com", "issues", "200") })
	s.change(func() { s.fields("200")["issuerestriction"] = M{"issuerestrictions": M{}} })
	until(t, "no limit", f, func() bool { return f.Sees("ann@x.com", "issues", "200") })
	s.change(func() { s.fields("100")["comment"] = M{"comments": []M{}, "total": 0} })
	until(t, "a deleted comment", f, func() bool { return f.Row("comments", "900") == nil && f.Row("access", "comments", "900") == nil })
	s.change(func() { delete(s.issues, "100") })
	until(t, "a deleted issue", f, func() bool { return f.Row("issues", "100") == nil && f.Row("access", "issues", "100") == nil })
}

func TestMovedIssueLeavesAtOnce(t *testing.T) {
	apptest.Local(t)
	s, f := small(), everything(t)
	g, end := s.source(t, connect.Settings{"projects": "P1"})
	defer end()
	g.least = time.Hour // so it is not the comparison that finds it
	defer running(t, g, f)()
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded && f.Row("comments", "900") != nil })
	if f.Row("issues", "200") != nil {
		t.Error("an issue of another project was sent")
	}
	s.change(func() {
		s.issues["100"]["fresh"], s.fields("100")["project"] = true, M{"id": "2", "key": "P2"}
	})
	until(t, "the issue moved away", f, func() bool {
		return f.Row("issues", "100") == nil && f.Row("access", "issues", "100") == nil && f.Row("comments", "900") == nil && f.Row("access", "comments", "900") == nil
	})
}

// second plays another connection that begins its first load while f was loaded long ago.
type second struct {
	*apptest.Feed
	mu     sync.Mutex
	loaded map[string]bool
}

func (s *second) Tables() []connect.Wanted {
	out := s.Feed.Tables()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range out {
		out[i].Loaded = s.loaded[out[i].Name]
	}
	return out
}

func (s *second) TableLoaded(_ context.Context, _, name string, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loaded[name] = true
	return nil
}

func TestSecondConnectionDoesNotStopRights(t *testing.T) {
	apptest.Local(t)
	s, f := small(), everything(t)
	g, end := s.source(t, nil)
	defer end()
	f.Run(func(ctx context.Context) error { return g.read(ctx, f) }, func() bool { return f.Tables()[0].Loaded && f.Sees("bob@x.com", "issues", "100") })

	reached, release := s.block("project = 2 ") // the load does not get on
	two := &second{Feed: f, loaded: map[string]bool{}}
	stop := running(t, g, two)
	<-reached
	s.change(func() { s.group = []string{"ann", "cat"} })
	until(t, "bob leaves the group", f, func() bool { return !f.Sees("bob@x.com", "issues", "100") })
	if two.finished() {
		t.Error("the load was not held back, so this test shows nothing")
	}
	release()
	until(t, "the load ends", f, func() bool { return two.finished() })
	stop()

	// Many small pages: between them, changes of issues arrive, too.
	s.change(func() {
		for i := range 400 {
			id := fmt.Sprint(300 + i)
			s.order, s.issues[id] = append(s.order, id), one(id, "2", M{"issuerestriction": M{"issuerestrictions": M{}}})
		}
		s.issues["100"]["fresh"], s.fields("100")["updated"] = true, "2026-03-01T10:00:00.000+0100"
		s.fields("100")["security"] = M{"id": "70"}
	})
	three := &second{Feed: f, loaded: map[string]bool{}}
	early := false
	defer running(t, g, three)()
	until(t, "an issue gets a security level", f, func() bool {
		early = !three.finished()
		return f.Sees("ann@x.com", "issues", "100") && f.Sees("cat@x.com", "issues", "100") && len(f.Row("access", "issues", "100")["limited_to"].([]any)) > 1
	})
	if !early {
		t.Error("the load ended first, so this test shows nothing")
	}
}

// finished says whether the first load is over.
func (s *second) finished() bool {
	return !slices.ContainsFunc(s.Tables(), func(w connect.Wanted) bool { return !w.Loaded })
}

func TestRestartLosesNothing(t *testing.T) {
	apptest.Local(t)
	s, f := small(), everything(t)
	g, end := s.source(t, nil)
	defer end()
	stop := running(t, g, f)
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded })
	until(t, "some rounds", f, func() bool {
		s.Lock()
		defer s.Unlock()
		n := 0
		for _, q := range s.asked {
			if strings.HasPrefix(q, "comment/list") {
				n++
			}
		}
		return n > 3
	})
	reached, release := s.block("issue/bulkfetch")
	s.change(func() {
		s.issues["100"]["fresh"], s.fields("100")["summary"], s.fields("100")["updated"] = true, "new", "2026-02-01T10:00:00.000+0100"
	})
	<-reached
	stop()
	release()
	var st struct {
		Later  appkit.IDSet  `json:"later"`
		Rights appkit.Pulses `json:"rights"`
	}
	if _, err := f.State(&st); err != nil {
		t.Fatal(err)
	}
	if !st.Later.Has(100) || st.Rights.People == nil || time.Since(st.Rights.People.From) > time.Minute || st.Rights.Items == nil || time.Since(st.Rights.Items.From) > time.Minute {
		t.Errorf("%+v", st)
	}
	s.change(func() { delete(s.issues["100"], "fresh") }) // the search does not list it any more
	defer running(t, g, f)()
	until(t, "the content", f, func() bool { return f.Row("issues", "100")["summary"] == "new" })
}

func TestLargeGroupIsCounted(t *testing.T) {
	apptest.Local(t)
	s := small()
	for i := range large {
		s.group = append(s.group, fmt.Sprint("u", i))
	}
	server := httptest.NewServer(s)
	defer server.Close()
	g, err := newSource(connect.Settings{"url": server.URL, "email": "a@x.com", "api_token": "t"})
	if err != nil {
		t.Fatal(err)
	}
	c := &crowd{source: g, pages: many + 1}
	size := func() int {
		d, err := c.read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		c.pages = many + 1
		return len(d.in["g"])
	}
	first := size()
	s.group[0] = "other" // one joins and one leaves: the number does not tell
	same := size()
	if slices.Contains(c.known["g"].people, "other") || !c.since.Equal(c.known["g"].at) {
		t.Error("the group was read again, or it is not said how old the list is")
	}
	c.known["g"].at = time.Now().Add(-complete)
	size()
	if !slices.Contains(c.known["g"].people, "other") {
		t.Error("the group was not read again after some minutes")
	}
	s.group = s.group[1:]
	if last := size(); first != large+3 || same != first || last != first-1 {
		t.Error(first, same, last)
	}
}

func TestIntervals(t *testing.T) {
	for want, s := range map[time.Duration]connect.Settings{time.Minute: {"people_minutes": 30}, 45 * time.Second: {"people_minutes": 20, "people_seconds": 45}, 30 * time.Second: {"people_seconds": 1}} {
		if got := peopleEvery(s); got != want {
			t.Errorf("%v: %v", s, got)
		}
	}
	l := &lane{share: 0.5, each: 2 * time.Second}
	l.asked.Store(10)
	l.spent.Store(pointsAnHour)
	if l.rest(false) != 20*time.Second || l.rest(true) != 2*time.Hour {
		t.Error(l.rest(false), l.rest(true))
	}
}

func TestManySchemes(t *testing.T) {
	r := &reader{source: &source{site: "x"}}
	projects := map[string]*project{}
	for i := range tooManyPlaces + 1 {
		id := fmt.Sprint(i)
		projects[id] = &project{ID: id, rules: rules{scheme: id, browse: []holder{{Type: "reporter"}}}}
	}
	before := projects["1"].mark()
	r.settle(projects)
	if !projects["1"].plain || projects["1"].mark() == before {
		t.Error("people get an entry for each scheme")
	}
	r.settle(map[string]*project{"1": projects["1"]})
	if !projects["1"].plain {
		t.Error("the names of people went back")
	}
}
