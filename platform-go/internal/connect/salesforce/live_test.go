package salesforce

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

func stampNow() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000+0000") }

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
func running(t *testing.T, read func(context.Context) error) func() {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- read(ctx) }()
	return func() {
		t.Helper()
		stop()
		if err := <-done; err != nil && ctx.Err() == nil {
			t.Fatal(err)
		}
	}
}

// remove takes rows out of a table without any notice.
func (o *org) remove(table string, which func(M) bool) {
	o.Lock()
	defer o.Unlock()
	o.rows[table] = slices.DeleteFunc(slices.Clone(o.rows[table]), which)
}

// block keeps requests waiting whose path has this end, until release is called.
func (o *org) block(end string) (reached chan struct{}, release func()) {
	reached, gate, once := make(chan struct{}), make(chan struct{}), false
	o.Lock()
	defer o.Unlock()
	o.hold = func(path string) func() {
		if !strings.HasSuffix(path, end) {
			return nil
		}
		if !once {
			once = true
			close(reached)
		}
		return func() { <-gate }
	}
	return reached, func() { o.Lock(); o.hold = nil; o.Unlock(); close(gate) }
}

func TestMemberIsRemovedDuringLongContent(t *testing.T) {
	apptest.Local(t)
	o := company()
	f := apptest.New(t, schema, "Account", "Contact", "access", "principals")
	defer running(t, o.reader(t, f))()
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded && f.Sees("bob@x.com", "Account", a2) })

	reached, release := o.block("/composite/sobjects/Account")
	defer release()
	o.Lock()
	o.rows["Account"][0]["Name"], o.rows["Account"][0]["SystemModstamp"] = "Uno", stampNow()
	o.Unlock()
	<-reached // the fields of the changed account do not come
	o.remove("GroupMember", func(M) bool { return true })
	until(t, "bob leaves the group", f, func() bool { return !f.Sees("bob@x.com", "Account", a2) })
	if f.Row("Account", a1)["Name"] == "Uno" {
		t.Error("the content was not held back, so this test shows nothing")
	}
}

func TestRemovedShareIsFoundByCounting(t *testing.T) { removedShare(t, 0) }

func TestRemovedShareIsFoundWhereCountingIsSlow(t *testing.T) { removedShare(t, 500) }

func removedShare(t *testing.T, slow int) {
	apptest.Local(t)
	o := company()
	o.page, o.slow = 500, slow
	old := "2020-01-01T00:00:00.000+0000"
	for i := range 1200 { // more than fits into one range
		id := ident("001", fmt.Sprintf("n%05d", i))
		o.rows["Account"] = append(o.rows["Account"], M{"Id": id, "Name": "N", "SystemModstamp": old})
		o.rows["AccountShare"] = append(o.rows["AccountShare"], M{"Id": ident("00r", fmt.Sprintf("n%05d", i)), "AccountId": id, "UserOrGroupId": team, "AccountAccessLevel": "Read", "LastModifiedDate": old})
	}
	f := apptest.New(t, schema, "access", "principals")
	read := o.reader(t, f)
	defer running(t, read)()
	lost, kept := ident("001", "n00700"), ident("001", "n00701")
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded && f.Sees("bob@x.com", "Account", lost) })
	until(t, "the comparison after the start", f, func() bool {
		o.Lock()
		defer o.Unlock()
		return slices.ContainsFunc(o.asked, func(q string) bool { return strings.HasPrefix(q, "SELECT COUNT() FROM AccountShare") })
	})
	o.Lock()
	jobs := len(o.jobs)
	o.Unlock()
	o.remove("AccountShare", func(m M) bool { return m["AccountId"] == lost })
	until(t, "the removed share", f, func() bool { return !f.Sees("bob@x.com", "Account", lost) })
	if !f.Sees("bob@x.com", "Account", kept) {
		t.Error("another account lost its share")
	}
	o.Lock()
	defer o.Unlock()
	if len(o.jobs) != jobs {
		t.Errorf("%d bulk jobs were needed to find one share", len(o.jobs)-jobs)
	}
}

func TestRulesActWithoutNewRows(t *testing.T) {
	apptest.Local(t)
	o := company()
	f := apptest.New(t, schema, "Account", "Contact", "access", "principals")
	defer running(t, o.reader(t, f))()
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded && f.Sees("ann@x.com", "Account", a1) })
	reached, release := o.block("/results") // no reading of all rights comes to an end
	defer release()
	o.Lock()
	o.models["Account"] = "Read"
	o.Unlock()
	until(t, "everybody sees all accounts", f, func() bool { return f.Sees("ann@x.com", "Account", a2) && f.Sees("bob@x.com", "Contact", c1) })
	if f.Sees("ann@x.com", "Contact", c2) {
		t.Error("a contact without an account is private")
	}
	<-reached
	o.Lock()
	o.models["Account"] = "Private"
	o.Unlock()
	until(t, "private again", f, func() bool { return !f.Sees("ann@x.com", "Account", a2) && !f.Sees("bob@x.com", "Contact", c1) })
	o.Lock()
	o.rules = []M{{"Id": ident("0rr", "1"), "TargetEntity": "Account", "EnforcementType": "Restrict"}}
	o.Unlock()
	until(t, "a restriction rule hides all", f, func() bool { return !f.Sees("ann@x.com", "Account", a1) })
}

func TestAnotherRole(t *testing.T) {
	apptest.Local(t)
	o := company()
	f := apptest.New(t, schema, "Account", "Contact", "access", "principals")
	defer running(t, o.reader(t, f))()
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded && f.Sees("boss@x.com", "Account", a1) })
	o.Lock()
	o.rows["User"][0]["UserRoleId"] = high // ann is beside her boss now
	o.Unlock()
	until(t, "the boss is no longer above", f, func() bool { return !f.Sees("boss@x.com", "Account", a1) && !f.Sees("boss@x.com", "Contact", c1) })
	if !f.Sees("ann@x.com", "Account", a1) {
		t.Error("the owner lost the account")
	}
}

// second plays another connection that begins its first load while f was loaded long ago.
type second struct {
	*apptest.Feed
	loaded map[string]bool
}

func (s *second) Tables() []connect.Wanted {
	out := s.Feed.Tables()
	for i := range out {
		out[i].Loaded = s.loaded[out[i].Name]
	}
	return out
}

func (s *second) TableLoaded(_ context.Context, _, name string, _ int64) error {
	s.loaded[name] = true
	return nil
}

func TestSecondConnectionDoesNotStopRights(t *testing.T) {
	apptest.Local(t)
	o := company()
	f := apptest.New(t, schema, "Account", "Contact", "access", "principals")
	f.Run(o.reader(t, f), func() bool { return f.Tables()[0].Loaded && f.Sees("bob@x.com", "Account", a2) })

	reached, release := o.block("/results") // the load does not get on
	defer release()
	two := &second{Feed: f, loaded: map[string]bool{}}
	defer running(t, o.reader(t, two))()
	<-reached
	o.Lock()
	o.rows["AccountShare"] = append(o.rows["AccountShare"], M{"Id": ident("00r", "new"), "AccountId": a1, "UserOrGroupId": bob, "AccountAccessLevel": "Read", "LastModifiedDate": stampNow()})
	o.Unlock()
	until(t, "a new share", f, func() bool { return f.Sees("bob@x.com", "Account", a1) && f.Sees("bob@x.com", "Contact", c1) })
	o.remove("GroupMember", func(M) bool { return true })
	until(t, "bob leaves the group", f, func() bool { return !f.Sees("bob@x.com", "Account", a2) })
	o.Lock()
	o.rows["Account"][0]["IsDeleted"], o.rows["Account"][0]["SystemModstamp"] = true, stampNow()
	o.Unlock()
	until(t, "a deleted account", f, func() bool { return f.Row("Account", a1) == nil && f.Row("access", "Account", a1) == nil })
	if len(two.loaded) > 0 {
		t.Error("the load was not held back, so this test shows nothing")
	}
}

func TestBudget(t *testing.T) {
	b := &budget{share: 0.5}
	if b.spend(); b.wait() != 0 {
		t.Error("it waits although the limit is not known")
	}
	b.heard(map[string][]string{"Sforce-Limit-Info": {"api-usage=10/24000"}})
	for range 500 { // the share of one hour
		b.spend()
	}
	if d := b.wait(); d > 10*time.Second {
		t.Error("it waits too early", d)
	}
	for range 50 {
		b.spend()
	}
	if d := b.wait(); d < 5*time.Minute || d > pause {
		t.Error("it does not wait for the used requests to come back:", d)
	}
	b.heard(map[string][]string{"Sforce-Limit-Info": {"api-usage=23900/24000"}})
	if d := b.wait(); d != pause {
		t.Error("it goes on although all requests of the day are nearly used:", d)
	}
}

// The console shows the measured delay from the stored state, under these names.
func TestDelayIsStored(t *testing.T) {
	apptest.Local(t)
	o := company()
	f := apptest.New(t, schema, "Account", "access", "principals")
	stop := running(t, o.reader(t, f))
	until(t, "first load", f, func() bool { return f.Tables()[0].Loaded })
	until(t, "some polls", f, func() bool {
		o.Lock()
		defer o.Unlock()
		n := 0
		for _, q := range o.asked {
			if strings.HasPrefix(q, "SELECT COUNT() FROM") {
				n++
			}
		}
		return n > 5
	})
	stop()
	var st struct {
		Rights appkit.Pulses `json:"rights"`
	}
	if _, err := f.State(&st); err != nil {
		t.Fatal(err)
	}
	for what, p := range map[string]*appkit.Pulse{"people": st.Rights.People, "items": st.Rights.Items} {
		if p == nil || time.Since(p.From) > time.Minute || p.Rounds == 0 {
			t.Errorf("%s: %+v", what, p)
		}
	}
}

func TestUnchangedTableIsNotReadAgain(t *testing.T) {
	apptest.Local(t)
	o := company()
	server := httptest.NewServer(o)
	defer server.Close()
	g, err := newSource(connect.Settings{"url": server.URL, "client_id": "c", "client_secret": "s"})
	if err != nil {
		t.Fatal(err)
	}
	old := "2020-01-01T00:00:00.000+0000"
	for i := range onePage {
		o.rows["GroupMember"] = append(o.rows["GroupMember"], M{"GroupId": team, "UserOrGroupId": ident("005", fmt.Sprintf("m%05d", i)), "SystemModstamp": old})
	}
	o.rows["GroupMember"][0]["SystemModstamp"] = old
	w := &watcher{source: g, objects: []*object{{name: "Account"}}, lists: map[string]*list{}}
	reads := func() (n int) {
		if _, err := w.people(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, q := range o.asked {
			if strings.HasPrefix(q, "SELECT GroupId") {
				n++
			}
		}
		o.asked = nil
		return n
	}
	var got []int
	got = append(got, reads(), reads(), reads()) // the sign of the first reading is not known
	o.rows["GroupMember"] = o.rows["GroupMember"][1:]
	got = append(got, reads())
	for i := 1; i < 10; i++ {
		o.rows["GroupMember"] = append(o.rows["GroupMember"], M{"GroupId": team, "UserOrGroupId": ident("005", fmt.Sprintf("z%05d", i)), "SystemModstamp": old})
	}
	got = append(got, reads())
	w.lists["GroupMember"].at = time.Now().Add(-complete)
	got = append(got, reads())
	if fmt.Sprint(got) != "[1 1 0 1 1 1]" {
		t.Error(got)
	}
}

func TestPacks(t *testing.T) {
	var asks []*question
	for range 12 {
		asks = append(asks, ask("query", "SELECT Id FROM X"), &question{address: version + "/sobjects/X/deleted/?start=1"})
	}
	got := packs(asks)
	if len(got) != 3 || len(got[0]) != 17 || len(got[1]) != 5 || len(got[2]) != 2 {
		t.Error(len(got))
	}
}
