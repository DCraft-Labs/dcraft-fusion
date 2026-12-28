package dropbox

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
	"dcraft/platform/internal/connect/docstore"
	"dcraft/platform/internal/connect/doctext"
)

func reader(s *source, f *apptest.Feed) func(context.Context) error {
	return func(ctx context.Context) error { return s.Reader.Read(ctx, f) }
}

func feed(t *testing.T) *apptest.Feed { return apptest.New(t, schema, "files", "access", "principals") }

// sees lists who reads a file: "abc" for Ann, Bob and Cat.
func sees(f *apptest.Feed, id string) (out string) {
	for _, who := range []string{"ann", "bob", "cat", "dan"} {
		if f.Sees(who+"@x.com", "files", id) {
			out += who[:1]
		}
	}
	return out
}

// Everything that takes rights away, one after the other, with one run of the source.
func TestFollow(t *testing.T) {
	b, open := start(t)
	f, s := feed(t), open(connect.Settings{"look_in": "both"})
	step := 0
	next := func(ok bool, change func()) bool {
		if ok {
			step++
			b.do(change)
		}
		return false
	}
	f.Run(reader(s, f), func() bool {
		row := f.Row("files", "id:b")
		switch step {
		case 0: // the members of folder 2 and those of folder 1 around it; who was only invited sees nothing
			return next(row != nil && row["text"] == "hello" && sees(f, "id:a") == "a" && sees(f, "id:b") == "abc" && sees(f, "id:c") == "abc" && sees(f, "id:p") == "b" && f.Len("files") == 4, func() {
				delete(b.rooms["2"].users, "a-bob")
				b.tell("shared_content_remove_member", asset("folder", "1", "/inner", "id:f2")) // named from the folder around it
			})
		case 1:
			return next(sees(f, "id:b") == "ac" && sees(f, "id:c") == "ac", func() {
				b.people["m-cat"]["groups"] = []string{}
			})
		case 2:
			return next(sees(f, "id:b") == "a", func() {
				b.rooms["2"].inherit = "no_inherit"
				b.rooms["2"].users["a-cat"] = "viewer"
				b.tell("shared_folder_change_members_inheritance_policy", asset("folder", "2", "", ""))
			})
		case 3:
			return next(sees(f, "id:b") == "c", func() {
				b.shared["id:a"] = people(map[string]string{"a-bob": "viewer", "a-cat": "no_access"})
				b.rooms["1"].files["/a.txt"]["has_explicit_shared_members"] = true
				b.tell("shared_content_add_member", asset("file", "1", "/a.txt", "id:a"))
			})
		case 4:
			return next(sees(f, "id:a") == "ab", func() {
				b.shared["id:a"] = nil
				b.tell("shared_content_remove_member", asset("file", "", "", "id:a")) // without its space
			})
		case 5:
			return next(sees(f, "id:a") == "a", func() { // from a folder of Cat to one of Ann
				b.put("1", "/moved.txt", "id:b")
				b.cut("2", "/deep/er/b.txt")
			})
		case 6:
			return next(row != nil && row["drive_id"] == "ns:1" && sees(f, "id:b") == "a", func() {
				b.put("2", "/new/c.txt", "id:c") // renamed: the same file
				b.cut("2", "/c.txt")
				b.put("2", "/new/deep/d.txt", "id:d")
			})
		case 7:
			return next(sees(f, "id:c") == "c" && sees(f, "id:d") == "c", func() { b.cut("2", "/new") }) // only the folder is named
		case 8:
			return next(f.Row("files", "id:c") == nil && f.Row("files", "id:d") == nil && f.Row("access", "files", "id:d") == nil, func() {
				b.people["m-bob"]["status"] = M{".tag": "suspended"}
			})
		case 9:
			return next(f.Row("files", "id:p") == nil, func() {
				b.closed["1"] = "archived"
				b.tell("team_folder_change_status", asset("folder", "1", "", ""))
			})
		}
		return sees(f, "id:a") == "" && sees(f, "id:b") == ""
	})
	for _, op := range f.Ops() {
		if op == "files DELETE [ns:1]" || op == "files UPSERT [ns:1]" {
			t.Error("a space was sent as a file")
		}
	}
}

func TestRestart(t *testing.T) {
	b, open := start(t)
	f := feed(t)
	f.Run(reader(open(nil), f), func() bool { return sees(f, "id:b") == "abc" && f.Row("files", "id:c") != nil && f.Len("files") == 3 })
	b.do(func() { // while nobody looks, and nothing in the log
		delete(b.rooms["2"].users, "a-bob")
		b.cut("2", "/c.txt")
		b.put("2", "/n.txt", "id:n")
	})
	f.Run(reader(open(nil), f), func() bool {
		return sees(f, "id:b") == "ac" && f.Row("files", "id:c") == nil && sees(f, "id:n") == "ac" && f.Row("files", "id:n") != nil
	})
	b.do(func() { b.expired = true }) // the place in the feed is no longer known
	b.do(func() { b.cut("2", "/n.txt"); b.rooms["1"].files = map[string]M{} })
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	s := open(nil)
	drives, err := s.Drives(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Changes(ctx, drives[0], drives[0].ID[len(prefix):]+" 0"); err != docstore.ErrExpired {
		t.Errorf("a cursor that is too old: %v", err)
	}
	if _, _, err := s.List(ctx, drives[0], "9 9"); err != docstore.ErrPage {
		t.Errorf("a listing that broke off: %v", err)
	}
}

// Without a word in the log the members of a folder are read again after a while.
func TestWithoutLog(t *testing.T) {
	b, open := start(t)
	s, f, told := open(nil), feed(t), false
	s.rights = 50 * time.Millisecond
	f.Run(reader(s, f), func() bool {
		if !told && sees(f, "id:b") == "abc" {
			told = true
			b.do(func() { delete(b.rooms["1"].users, "a-ann") }) // the folder around it
		}
		return told && sees(f, "id:b") == "bc" && sees(f, "id:a") == ""
	})
}

// Rights that cannot be read, wholly or in part, give nobody anything by mistake.
func TestUnreadable(t *testing.T) {
	b, open := start(t)
	b.rooms["2"].groups = map[string]string{"g-far": "viewer"}
	b.rooms["2"].users["a-cat"] = "traverse"
	b.rooms["3"] = &room{kind: "shared_folder", name: "Three", inherit: "inherit", users: map[string]string{"a-bob": "viewer"}, files: map[string]M{}}
	b.rooms["4"] = &room{kind: "shared_folder", name: "Four", inherit: "inherit", parent: "3", users: map[string]string{"a-cat": "viewer"}, files: map[string]M{}}
	b.rooms["5"] = &room{kind: "shared_folder", name: "Five", inherit: "inherit", parent: "root", users: map[string]string{"a-cat": "gazer", "a-bob": "viewer"}, files: map[string]M{}}
	b.put("3", "/3.txt", "id:3")
	b.put("4", "/4.txt", "id:4")
	b.put("5", "/5.txt", "id:5")
	b.refuse["sharing/list_folder_members 3"] = 409
	b.shared["id:4"] = []M{{"access_type": M{".tag": "viewer"}, "user": nil}}
	b.put("4", "/4.txt", "id:4")
	f := feed(t)
	f.Run(reader(open(nil), f), func() bool { return f.Len("access") == 6 && f.Len("principals") == 4 && f.Len("files") == 6 })
	for id, want := range map[string]string{"id:3": " " + appkit.Unknown, "id:4": "c " + appkit.Partly, "id:5": "b " + appkit.Partly, "id:b": "ab " + appkit.Partly} {
		if got := sees(f, id) + " " + f.Row("access", "files", id)["state"].(string); got != want {
			t.Errorf("%s: %q instead of %q", id, got, want)
		}
	}
}

func TestChoice(t *testing.T) {
	for name, c := range map[string]struct {
		set  connect.Settings
		want string
	}{
		"shared":        {nil, "ns:1 ns:2"},
		"private":       {connect.Settings{"look_in": "private folders"}, "ns:h-ann ns:h-bob ns:h-cat"}, // not of who is suspended
		"one person":    {connect.Settings{"look_in": "private folders", "users": "BOB@x.com"}, "ns:h-bob"},
		"by name":       {connect.Settings{"folders": "work, ALL\n"}, "ns:1 ns:2"}, // and what is in it
		"by ID":         {connect.Settings{"folders": "2"}, "ns:2"},
		"nothing fits":  {connect.Settings{"folders": "zebra"}, ""},
		"both, one, me": {connect.Settings{"look_in": "both", "folders": "inner", "users": "ann@x.com"}, "ns:2 ns:h-ann"},
	} {
		_, open := start(t)
		list, err := open(c.set).Drives(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range list {
			got = append(got, d.ID)
		}
		slices.Sort(got)
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestText(t *testing.T) {
	_, open := start(t)
	s, no := open(nil), false
	if _, err := s.Drives(context.Background()); err != nil {
		t.Fatal(err)
	}
	paper := entry{ID: "id:x", Name: "Plan.paper", Download: &no}
	paper.Export = &struct {
		As      string   `json:"export_as"`
		Options []string `json:"export_options"`
	}{As: "pages", Options: []string{"markdown"}}
	odd := entry{ID: "id:y", Name: "a.gdraw", Download: &no}
	for _, c := range []struct {
		e     entry
		state string
		text  string
	}{{paper, doctext.Read, "# markdown"}, {odd, doctext.Unsupported, ""}, {entry{ID: "id:z", Name: "a.png"}, doctext.NoText, ""}, {entry{ID: "id:z", Name: "a.txt"}, doctext.Read, "hello"}} {
		got, err := s.Text(context.Background(), docstore.Item{Drive: "ns:1", ID: c.e.ID, Name: c.e.Name, Extra: c.e})
		if err != nil || got.State != c.state || got.Text != c.text {
			t.Errorf("%s: %+v %v", c.e.Name, got, err)
		}
	}
}

func TestTree(t *testing.T) {
	file := func(p, id string) entry { return entry{tag: tag{"file"}, ID: id, Path: p} }
	folder := func(p, id string) entry { return entry{tag: tag{"folder"}, ID: id, Path: p} }
	gone := func(p string) entry { return entry{tag: tag{"deleted"}, Path: p} }
	x := &tree{}
	for i, c := range []struct {
		in   []entry
		want string
	}{
		{[]entry{file("/a/b/1", "1"), folder("/a", "A"), file("/a/2", "2"), file("/ab", "3")}, ""},
		{[]entry{gone("/a/b"), file("/c/1", "1")}, ""}, // moved, in either order
		{[]entry{file("/d/1", "1"), gone("/c")}, ""},
		{[]entry{folder("/z", "A"), gone("/a"), file("/z/2", "2")}, ""},
		{[]entry{file("/ab", "4")}, "3"},     // another file in its place
		{[]entry{file("/z", "5")}, "2"},      // a file where a folder was
		{[]entry{gone("/x"), gone("/")}, ""}, // unknown
		{[]entry{gone("/d")}, "1"},
	} {
		got := x.apply(c.in)
		slices.Sort(got)
		if strings.Join(got, " ") != c.want {
			t.Errorf("%d: %v", i, got)
		}
	}
	if left, all := x.empty(); len(left) != 2 || all {
		t.Errorf("left: %v %v", left, all)
	}
}

func TestCheck(t *testing.T) {
	for name, c := range map[string]struct {
		set    connect.Settings
		refuse string
		status int
		want   string
	}{
		"fine":     {},
		"stranger": {set: connect.Settings{"look_in": "both", "users": "zoe@x.com"}, want: "not active"},
		"choice":   {set: connect.Settings{"folders": "zebra"}, want: "no folder"},
		"personal": {refuse: "team/token/get_authenticated_admin", status: 400, want: "Personal accounts cannot be read"},
		"people":   {refuse: "team/members/list_v2", status: 401, want: "members.read"},
		"groups":   {refuse: "team/groups/list", status: 401, want: "groups.read"},
		"spaces":   {refuse: "team/namespaces/list", status: 401, want: "team_data.member"},
		"log":      {refuse: "team_log/get_events", status: 403, want: "events.read"},
		"files":    {refuse: "files/list_folder/get_latest_cursor", status: 401, want: "files.metadata.read"},
		"sharing":  {refuse: "sharing/get_folder_metadata", status: 401, want: "sharing.read"},
		"closed":   {refuse: "files/list_folder/get_latest_cursor", status: 422, want: "none of the chosen folders"},
	} {
		b, open := start(t)
		if c.refuse != "" {
			b.refuse[c.refuse] = c.status
		}
		err := open(c.set).Check(context.Background())
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if s, err := open(context.Background(), connect.Settings{"app_key": "k", "app_secret": "s", "refresh_token": "r", "look_in": "attic"}); err == nil || s != nil {
		t.Error("an unknown choice was accepted")
	}
}

// A mail address that nobody verified may be somebody else's, so it must not open anything.
func TestUnverifiedAddress(t *testing.T) {
	b, open := start(t)
	b.do(func() { b.people["m-bob"]["email_verified"] = false })
	f := feed(t)
	f.Run(reader(open(nil), f), func() bool { return sees(f, "id:b") == "ac" && f.Row("principals", memberID("m-bob")) != nil })
	if got := f.Row("principals", memberID("m-bob")); got["email"] != nil && got["email"] != "" || got["note"] == nil {
		t.Errorf("%v", got)
	}
}
