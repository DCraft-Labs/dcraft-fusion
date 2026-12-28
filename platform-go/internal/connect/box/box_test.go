package box

import (
	"context"
	"dcraft/platform/internal/connect/doctext"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

func reader(s *source, f *apptest.Feed) func(context.Context) error {
	return func(ctx context.Context) error { return s.Reader.Read(ctx, f) }
}

func feed(t *testing.T) *apptest.Feed { return apptest.New(t, schema, "files", "access", "principals") }

// sees lists who reads a file: "abc" for Ann, Bob and Cat.
func sees(f *apptest.Feed, id string) (out string) {
	for _, who := range []string{"ann", "bob", "cat", "left", "app"} {
		if f.Sees(who+"@x.com", "files", id) {
			out += who[:1]
		}
	}
	return out
}

func TestGrant(t *testing.T) {
	past, later := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	off := false
	for name, c := range map[string]struct {
		role, status, kind string
		ends               *time.Time
		active             *bool
		previewers         bool
		want               string
		odd                bool
	}{
		"viewer":               {role: "viewer", status: "accepted", kind: "user", want: "box/user/7"},
		"editor group":         {role: "editor", status: "accepted", kind: "group", want: "box/group/7"},
		"viewer uploader":      {role: "viewer uploader", status: "accepted", kind: "user", want: "box/user/7"},
		"uploader":             {role: "uploader", status: "accepted", kind: "user"},
		"previewer":            {role: "previewer", status: "accepted", kind: "user"},
		"previewer uploader":   {role: "previewer uploader", status: "accepted", kind: "user"},
		"previewer, allowed":   {role: "previewer", status: "accepted", kind: "user", previewers: true, want: "box/user/7"},
		"pending":              {role: "viewer", status: "pending", kind: "user"},
		"rejected":             {role: "viewer", status: "rejected", kind: "user"},
		"new status":           {role: "viewer", status: "frozen", kind: "user", odd: true},
		"new role":             {role: "gazer", status: "accepted", kind: "user", odd: true},
		"new sort of receiver": {role: "viewer", status: "accepted", kind: "robot", odd: true},
		"deactivated":          {role: "viewer", status: "accepted", kind: "user", active: &off},
		"ends later":           {role: "viewer", status: "accepted", kind: "user", ends: &later, want: "box/user/7"},
		"ended":                {role: "viewer", status: "accepted", kind: "user", ends: &past, want: "box/user/7"}, // Rights compares the time
	} {
		in := collaboration{Role: c.role, Status: c.status, Expires: c.ends}
		in.For = &struct {
			Type, ID string
			Active   *bool `json:"is_active"`
		}{c.kind, "7", c.active}
		got, who := &grants{}, ""
		(&source{previewers: c.previewers}).grant(got, in)
		for _, to := range got.list {
			who += to.who
		}
		if who != c.want || got.odd != c.odd {
			t.Errorf("%s: %q %v", name, who, got.odd)
		}
	}
}

// Everything that takes rights away, one after the other, with one run of the source.
func TestFollow(t *testing.T) {
	b, open := start(t)
	f, s := feed(t), open(nil)
	step := 0
	next := func(ok bool, change func()) bool {
		if ok {
			step++
			b.do(change)
		}
		return false
	}
	f.Run(reader(s, f), func() bool {
		text := ""
		if row := f.Row("files", "100"); row != nil {
			text, _ = row["text"].(string)
		}
		switch step {
		case 0: // the owner, who was invited above, and the group; the link of the company gives nobody anything
			return next(text == "hello" && sees(f, "100") == "abc" && sees(f, "101") == "a" && sees(f, "200") == "b" && f.Len("files") == 3, func() {
				b.collabs["folder:10"] = nil
				b.tell("COLLABORATION_REMOVE", aboutItem("folder", "10", "1"), nil)
			})
		case 1: // Bob lost a folder two levels above
			return next(sees(f, "100") == "ac", func() {
				b.groups["5"] = []string{"4"}
				b.tell("GROUP_REMOVE_USER", M{"type": "user", "id": 3}, M{"group_id": 5})
			})
		case 2:
			return next(sees(f, "100") == "a", func() {
				b.collabs["folder:11"] = []M{invite("user", "3", "viewer")}
				b.tell("COLLABORATION_ACCEPT", M{"type": "strange"}, nil) // names no item
			})
		case 3:
			return next(sees(f, "100") == "ac", func() {
				b.nodes["100"].parent = "0" // out of the shared folder
				b.tell("MOVE", aboutItem("file", "100", "1"), nil)
			})
		case 4:
			return next(sees(f, "100") == "a", func() {
				b.nodes["100"].parent = "11"
				b.tell("MOVE", aboutItem("file", "100", "1"), nil)
			})
		case 5:
			return next(sees(f, "100") == "ac", func() { // Bob is the owner now
				for _, k := range []string{"folder:10", "folder:11", "100"} {
					b.nodes[k].owner = "2"
				}
				b.collabs["folder:10"] = []M{invite("user", "1", "editor")}
				b.tell("COLLABORATION_ROLE_CHANGE", aboutItem("folder", "10", "1"), nil)
			})
		case 6:
			row := f.Row("files", "100")
			return next(sees(f, "100") == "abc" && row != nil && row["drive_id"] == "user:2", func() {
				b.nodes["folder:11"].trashed = true // only the folder is named
				b.tell("DELETE", aboutItem("folder", "11", "2"), nil)
			})
		case 7:
			return next(f.Row("files", "100") == nil && f.Row("access", "files", "100") == nil, func() {
				b.nodes["folder:11"].trashed = false
				b.tell("UNDELETE", aboutItem("folder", "11", "2"), nil)
			})
		case 8:
			return next(sees(f, "100") == "abc", func() {
				b.users["2"]["status"] = "inactive"
				b.tell("EDIT_USER", M{"type": "user", "id": "2"}, nil)
			})
		}
		return f.Row("files", "100") == nil && f.Row("files", "200") == nil && sees(f, "101") == "a"
	})
}

func TestRestart(t *testing.T) {
	b, open := start(t)
	f := feed(t)
	first := open(nil)
	f.Run(reader(first, f), func() bool { return sees(f, "100") == "abc" && sees(f, "200") == "b" && f.Row("files", "200") != nil })
	b.do(func() { // while nobody looks
		b.collabs["folder:10"], b.nodes["200"].trashed = nil, true
		b.nodes["102"] = &node{kind: "file", name: "new.txt", parent: "11", owner: "1"}
		b.tell("COLLABORATION_REMOVE", aboutItem("folder", "10", "1"), nil)
		b.tell("DELETE", aboutItem("file", "200", "2"), nil)
		b.tell("UPLOAD", aboutItem("file", "102", "1"), nil)
	})
	f.Run(reader(open(nil), f), func() bool {
		return sees(f, "100") == "ac" && f.Row("files", "200") == nil && f.Row("files", "102") != nil && sees(f, "102") == "ac"
	})
	// A place that is older than the stream: everything is compared.
	b.do(func() { b.nodes["102"].trashed, b.log = true, nil })
	old := fmt.Sprint("@", time.Now().Add(-14*24*time.Hour).Unix())
	f.Edit(func(state string) string {
		for _, p := range strings.Split(state, `"token":"`)[1:] {
			token, _, _ := strings.Cut(p, `"`)
			pos, _, _ := strings.Cut(token, "@")
			state = strings.ReplaceAll(state, token, pos+old)
		}
		return state
	})
	f.Run(reader(open(nil), f), func() bool { return f.Row("files", "102") == nil && sees(f, "100") == "ac" })
}

func TestExpired(t *testing.T) {
	b, open := start(t)
	s := open(nil)
	if _, err := s.Drives(context.Background()); err != nil {
		t.Fatal(err)
	}
	drives, _ := s.Drives(context.Background())
	b.old = "7"
	for token, want := range map[string]string{
		"": "too old", "7@": "too old",
		fmt.Sprint("7@", time.Now().Add(-48*time.Hour).Unix()): "too old",
		fmt.Sprint("7@", time.Now().Unix()):                    "answered 400", // a passing fault must not start a comparison
	} {
		if _, err := s.Changes(context.Background(), drives[0], token); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", token, err)
		}
	}
}

// Rights that cannot be read, wholly or in part, give nobody anything by mistake.
func TestUnreadable(t *testing.T) {
	b, open := start(t)
	b.refuse["/folders/10/collaborations"] = 403
	b.nodes["201"] = &node{kind: "file", name: "d.txt", parent: "0", owner: "2"}
	b.nodes["202"] = &node{kind: "picture", name: "e.txt", parent: "0", owner: "2"}
	b.collabs["200"] = []M{invite("user", "1", "gazer"), invite("user", "3", "viewer")}
	b.collabs["201"] = []M{{"role": "viewer", "status": "accepted", "accessible_by": nil}}
	f := feed(t)
	f.Run(reader(open(nil), f), func() bool { return f.Len("access") == 4 && f.Len("principals") > 0 && f.Len("files") == 4 })
	if sees(f, "100") != "" || f.Row("access", "files", "100")["state"] != appkit.Unknown {
		t.Errorf("a folder that cannot be read: %v", f.Row("access", "files", "100"))
	}
	if sees(f, "200") != "bc" || f.Row("access", "files", "200")["state"] != appkit.Partly || sees(f, "201") != "b" {
		t.Errorf("an odd entry: %v", f.Row("access", "files", "200"))
	}
	if sees(f, "101") != "a" || !strings.Contains(fmt.Sprint(f.Row("access", "files", "101")["readers"]), "box/enterprise-link/77") {
		t.Errorf("a link: %v", f.Row("access", "files", "101"))
	}
}

func TestPeople(t *testing.T) {
	b, open := start(t)
	s := open(nil)
	s.Poll = 0
	ctx := context.Background()
	if _, err := s.Drives(ctx); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		list, err := s.People(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range list {
			slices.Sort(p.Matches)
			out = append(out, strings.TrimSpace(p.ID+" "+strings.Join(p.Matches, ",")+" "+p.State))
		}
		slices.Sort(out)
		return strings.Join(out, "; ")
	}
	base := "box/user/1 box/user/1; box/user/2 box/user/2; "
	if got := read(); got != "box/group/5; "+base+"box/user/3 box/group/5,box/user/3; box/user/9 box/user/9" { // not the one who left
		t.Error(got)
	}
	calls := b.asked["/users"] + b.asked["/groups"]
	if read(); b.asked["/users"]+b.asked["/groups"] != calls {
		t.Error("people were read again although no event named them")
	}
	b.groups["5"], b.groups["6"] = nil, []string{"1"}
	b.tell("GROUP_REMOVE_USER", M{"type": "user", "id": "3"}, M{"group_id": "5"})
	b.tell("GROUP_CREATION", M{"type": "group", "id": "6"}, nil)
	b.users["3"]["status"] = "inactive"
	b.tell("EDIT_USER", M{"type": "user", "id": 3}, nil)
	if got := read(); got != "box/group/5; box/group/6; box/user/1 box/group/6,box/user/1; box/user/2 box/user/2; box/user/9 box/user/9" {
		t.Error(got)
	}
	b.refuse["/groups/6/memberships"] = 400 // more members than Box lets us page through
	b.tell("GROUP_ADD_USER", nil, nil)      // it does not say which group
	if got := read(); !strings.Contains(got, "box/group/6  "+appkit.Unknown) {
		t.Error(got)
	}
}

func TestCheck(t *testing.T) {
	for name, c := range map[string]struct {
		set    connect.Settings
		refuse string
		want   string
	}{
		"fine":      {},
		"stranger":  {set: connect.Settings{"users": "ann@x.com, zoe@x.com"}, want: "not active"},
		"people":    {refuse: "/users", want: "Manage users"},
		"events":    {refuse: "/events", want: "Manage enterprise properties"},
		"groups":    {refuse: "/groups", want: "Manage groups"},
		"as others": {refuse: "/folders/0", want: "as-user"},
	} {
		b, open := start(t)
		if c.refuse != "" {
			b.refuse[c.refuse] = 403
		}
		err := open(c.set).Check(context.Background())
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, set := range []connect.Settings{{"client_id": "c", "client_secret": "s", "enterprise_id": "../7"},
		{"client_id": "c", "client_secret": "s", "enterprise_id": "7", "folder_ids": "10"}} {
		if s, err := open(context.Background(), set); err == nil || s != nil {
			t.Errorf("%v was accepted", set)
		}
	}
}

// Only some folders of one person: a folder that leaves them takes its files along.
func TestFolders(t *testing.T) {
	b, open := start(t)
	f := feed(t)
	moved := false
	f.Run(reader(open(connect.Settings{"users": "Ann@x.com", "folder_ids": "10"}), f), func() bool {
		if !moved && f.Row("files", "100") != nil && sees(f, "100") == "abc" && f.Len("files") == 1 {
			moved = true
			b.do(func() {
				b.nodes["folder:11"].parent = "0"
				b.tell("MOVE", aboutItem("folder", "11", "1"), nil)
			})
		}
		return moved && f.Len("files") == 0 && f.Len("access") == 0
	})
}

// A photo is only downloaded when a service for pictures was named.
func TestPhotoWithAService(t *testing.T) {
	b, open := start(t)
	b.nodes["100"].name = "a.jpg"
	f := apptest.New(t, schema, "files", "access")
	s := open(nil)
	f.Run(func(ctx context.Context) error { return s.Reader.Read(ctx, f) }, func() bool { return f.Row("files", "100")["text_state"] == doctext.NoText })
	s = open(nil)
	f.Run(func(ctx context.Context) error {
		return s.Reader.Read(doctext.With(ctx, &doctext.Helpers{Mark: "m", PictureBy: "the service", Picture: func(_ context.Context, data []byte, mime string) (string, error) {
			return mime + " of " + string(data), nil
		}}), f)
	}, func() bool { return f.Row("files", "100")["text"] == "image/jpeg of hello" })
}
