package docstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
	"dcraft/platform/internal/connect/doctext"
)

// disk is a store in memory. The place in its change feed is a number of changes.
type disk struct {
	mu      sync.Mutex
	files   map[string]Item
	readers map[string][]string // of a file, or of the folder it is in
	ends    map[string]time.Time
	changes []string // keys
	groups  map[string][]string
	slow    chan struct{} // while it is open for reading, Text of "slow" files hangs
	pages   int           // List gives one file at a time and waits this many milliseconds
	broken  error         // of Children
	stuck   bool          // List never comes to an end and shows nothing
	top     []string      // who is a member of the whole drive
	lag     time.Duration // of Changes
}

func (d *disk) with(f func()) { d.mu.Lock(); defer d.mu.Unlock(); f() }

func (d *disk) Drives(context.Context) ([]Drive, error) { return []Drive{{ID: "D", Name: "D"}}, nil }

func (d *disk) Start(context.Context, Drive) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strconv.Itoa(len(d.changes)), nil
}

func (d *disk) all(in func(Item) bool) (out []Item) {
	for i := range 1000 {
		if it, ok := d.files[fmt.Sprintf("f%03d", i)]; ok && in(it) {
			out = append(out, it)
		}
	}
	for _, k := range []string{"dir", "sub", "slow"} {
		if it, ok := d.files[k]; ok && in(it) {
			out = append(out, it)
		}
	}
	return out
}

func (d *disk) List(ctx context.Context, _ Drive, page string) ([]Item, string, error) {
	d.mu.Lock()
	all, wait, stuck := d.all(func(Item) bool { return true }), d.pages, d.stuck
	d.mu.Unlock()
	if stuck {
		return nil, "on", appkit.Sleep(ctx, 5*time.Millisecond)
	}
	if wait == 0 {
		return all, "", nil
	}
	at, _ := strconv.Atoi(page)
	if err := appkit.Sleep(ctx, time.Duration(wait)*time.Millisecond); err != nil || at >= len(all) {
		return nil, "", err
	}
	return all[at : at+1], strconv.Itoa(at + 1), nil
}

func (d *disk) Changes(ctx context.Context, _ Drive, token string) (Page, error) {
	_ = appkit.Sleep(ctx, d.lag)
	d.mu.Lock()
	defer d.mu.Unlock()
	from, _ := strconv.Atoi(token)
	p := Page{Next: strconv.Itoa(len(d.changes))}
	for _, k := range d.changes[from:] {
		if it, ok := d.files[k]; ok {
			p.Items = append(p.Items, it)
		} else {
			p.Gone = append(p.Gone, k)
		}
	}
	return p, nil
}

func (d *disk) Children(_ context.Context, folder Item, _ string) ([]Item, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if folder.Key == "sub" && d.broken != nil {
		return nil, "", d.broken
	}
	return d.all(func(it Item) bool { return it.Parent == folder.Key || it.Parent == "" && folder.Key == "D" }), "", nil
}

func (d *disk) Top(_ context.Context, _ Drive) (Item, error) {
	return Item{Key: "D", ID: "D", Folder: true}, nil
}

func (d *disk) Find(_ context.Context, _ Drive, key string) (Item, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	it, ok := d.files[key]
	return it, ok, nil
}

func (d *disk) Rights(_ context.Context, it Item) (appkit.Access, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := appkit.Access{State: appkit.Known, Readers: slices.Clone(d.top)}
	for at := it; at.Key != ""; at = d.files[at.Parent] {
		a.Readers = append(a.Readers, d.readers[at.Key]...)
	}
	if end, ok := d.ends[it.Key]; ok {
		if time.Now().Before(end) {
			a.Readers = append(a.Readers, "guest")
			a.Ends(end)
		}
	}
	return a, nil
}

func (d *disk) Text(ctx context.Context, it Item) (doctext.Result, error) {
	if it.Key == "slow" {
		select {
		case <-d.slow:
		case <-ctx.Done():
			return doctext.Result{}, ctx.Err()
		}
	}
	if it.MIME == "scan" && doctext.MarkOf(ctx) != "" {
		return doctext.Extract(ctx, doctext.KindFor(ctx, "a.png", ""), nil, 1000), nil
	}
	if it.MIME == "scan" {
		return doctext.Result{State: doctext.NoText, Note: "no text found"}, nil
	}
	return doctext.Result{Text: "text", State: doctext.Read}, nil
}

func (d *disk) People(context.Context) ([]appkit.Principal, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []appkit.Principal
	for who, groups := range d.groups {
		out = append(out, appkit.Principal{ID: who, Kind: "person", Email: who + "@x.com", Matches: append([]string{who}, groups...)})
	}
	return out, nil
}

func newDisk(n int) *disk {
	d := &disk{files: map[string]Item{}, readers: map[string][]string{}, ends: map[string]time.Time{}, slow: make(chan struct{}),
		groups: map[string][]string{"ann": {"team"}, "bob": {"others"}, "guest": {}}}
	for i := range n {
		k := fmt.Sprintf("f%03d", i)
		d.files[k], d.readers[k] = Item{Key: k, ID: k, Name: k}, []string{"team"}
	}
	return d
}

func (d *disk) reader(f *apptest.Feed) func(context.Context) error {
	return func(ctx context.Context) error {
		r := &Reader{Store: d, Schema: "disk", Poll: 30 * time.Millisecond, Sweep: time.Hour, People: 20 * time.Millisecond}
		return r.Read(ctx, f)
	}
}

func TestRightsDoNotWaitForContent(t *testing.T) {
	d := newDisk(3)
	f := apptest.New(t, "disk", "files", "access", "principals")
	f.Run(d.reader(f), func() bool { return f.Tables()[0].Loaded })
	f.Run(d.reader(f), func() bool {
		d.with(func() {
			if len(d.changes) == 0 { // a file whose content takes for ever, and then a right that ends
				d.files["slow"] = Item{Key: "slow", ID: "slow", Name: "slow"}
				d.readers["f001"], d.changes = nil, []string{"slow", "f001"}
			}
		})
		return !f.Sees("ann@x.com", "files", "f001") && f.Row("access", "files", "slow") != nil
	})
	if f.Row("files", "slow") != nil {
		t.Error("the content was not to be read yet")
	}
	close(d.slow) // the file was noted before the stop, so it is read after the start
	f.Run(d.reader(f), func() bool { return f.Row("files", "slow")["text"] == "text" })
}

// A person leaves a group while the content of one file takes for ever.
func TestPeopleDoNotWaitForContent(t *testing.T) {
	d := newDisk(20)
	f := apptest.New(t, "disk", "files", "access", "principals")
	f.Run(d.reader(f), func() bool { return f.Tables()[0].Loaded })
	d.with(func() {
		for i := range 20 {
			d.changes = append(d.changes, fmt.Sprintf("f%03d", i))
		}
		d.groups["ann"] = nil
	})
	f.Run(d.reader(f), func() bool { return !f.Sees("ann@x.com", "files", "f001") })
}

// A second connection loads for a long time. The first one must hear about removed rights meanwhile.
func TestRightsDuringALoad(t *testing.T) {
	d := newDisk(200)
	f := apptest.New(t, "disk", "access", "principals")
	f.Run(d.reader(f), func() bool { return f.Tables()[1].Loaded })
	if !f.Sees("ann@x.com", "files", "f150") || !f.Sees("ann@x.com", "files", "f199") {
		t.Fatal("ann sees nothing")
	}
	f.Add("disk", "files")
	d.with(func() { d.pages = 10 }) // the load takes two seconds
	f.Run(d.reader(f), func() bool {
		d.with(func() { d.readers["f199"], d.changes = nil, []string{"f199"} })
		return !f.Sees("ann@x.com", "files", "f199")
	})
	d.with(func() { d.groups["ann"] = nil })
	f.Run(d.reader(f), func() bool { return !f.Sees("ann@x.com", "files", "f150") })
	if f.Tables()[2].Loaded {
		t.Error("the load was over already, so this proves nothing")
	}
	d.with(func() { d.pages = 0 })
	f.Run(d.reader(f), func() bool { return f.Tables()[2].Loaded && f.Len("files") == 200 })
}

// The service stops in the middle of bringing a changed folder to what is in it.
func TestFolderChangeSurvivesAStop(t *testing.T) {
	d := newDisk(4)
	d.files["dir"], d.files["sub"] = Item{Key: "dir", ID: "dir", Folder: true}, Item{Key: "sub", ID: "sub", Folder: true, Parent: "dir"}
	d.readers = map[string][]string{"dir": {"team"}}
	for k, parent := range map[string]string{"f000": "dir", "f001": "dir", "f002": "sub", "f003": "sub"} {
		it := d.files[k]
		it.Parent = parent
		d.files[k] = it
	}
	f := apptest.New(t, "disk", "files", "access", "principals")
	f.Run(d.reader(f), func() bool { return f.Tables()[0].Loaded && f.Sees("ann@x.com", "files", "f003") })
	d.with(func() {
		d.readers["dir"], d.changes, d.broken = nil, []string{"dir"}, errors.New("the server is down")
	})
	if err := d.reader(f)(context.Background()); err == nil || !strings.Contains(err.Error(), "down") {
		t.Fatal(err)
	}
	d.with(func() { d.broken = nil })
	f.Run(d.reader(f), func() bool {
		return !f.Sees("ann@x.com", "files", "f000") && !f.Sees("ann@x.com", "files", "f002") && !f.Sees("ann@x.com", "files", "f003")
	})
}

// tree puts f000 and f001 into "dir", and f002 and f003 into "sub", which is in "dir".
func tree() *disk {
	d := newDisk(4)
	d.files["dir"], d.files["sub"] = Item{Key: "dir", ID: "dir", Folder: true}, Item{Key: "sub", ID: "sub", Folder: true, Parent: "dir"}
	for k, parent := range map[string]string{"f000": "dir", "f001": "dir", "f002": "sub", "f003": "sub"} {
		it := d.files[k]
		it.Parent = parent
		d.files[k] = it
	}
	d.readers = map[string][]string{"dir": {"team"}}
	return d
}

// A folder gets new rights through the one above it and later its old ones back. What is in it
// must follow both times.
func TestAFolderGetsItsOldRightsBack(t *testing.T) {
	d := tree()
	f := apptest.New(t, "disk", "files", "access", "principals")
	stop := f.Start(d.reader(f))
	defer stop()
	f.Until(func() bool { return f.Tables()[0].Loaded && f.Sees("ann@x.com", "files", "f003") })
	time.Sleep(300 * time.Millisecond) // the comparison after the start
	d.with(func() { d.stuck = true })  // none repairs anything from here on
	d.with(func() { d.readers["dir"], d.changes = []string{"others"}, append(d.changes, "dir") })
	f.Until(func() bool { return f.Sees("bob@x.com", "files", "f003") && !f.Sees("ann@x.com", "files", "f003") })
	d.with(func() {
		it := d.files["sub"]
		it.Parent = ""
		d.files["sub"], d.readers["sub"], d.changes = it, []string{"team"}, append(d.changes, "sub")
	})
	f.Until(func() bool {
		return !f.Sees("bob@x.com", "files", "f002") && !f.Sees("bob@x.com", "files", "f003") && f.Sees("ann@x.com", "files", "f003")
	})
}

// The listing reads the files first and their folder last. In between the folder changes.
func TestAFolderChangesDuringAListing(t *testing.T) {
	d := tree()
	d.pages = 40
	f := apptest.New(t, "disk", "files", "access", "principals")
	stop := f.Start(d.reader(f))
	defer stop()
	f.Until(func() bool { return f.Sees("ann@x.com", "files", "f003") })
	d.with(func() { d.readers["dir"], d.changes = nil, append(d.changes, "dir") })
	f.Until(func() bool { return f.Tables()[0].Loaded })
	d.with(func() { d.stuck = true })
	f.Until(func() bool { return !f.Sees("ann@x.com", "files", "f000") && !f.Sees("ann@x.com", "files", "f003") })
}

// Whoever is taken out of the whole drive loses everything in it, although no feed names a file.
func TestTheMembersOfADriveChange(t *testing.T) {
	d := tree()
	d.top, d.readers = []string{"team"}, nil
	f := apptest.New(t, "disk", "files", "access", "principals")
	stop := f.Start(d.reader(f))
	defer stop()
	f.Until(func() bool { return f.Tables()[0].Loaded && f.Sees("ann@x.com", "files", "f003") })
	time.Sleep(300 * time.Millisecond) // the comparison after the start
	d.with(func() { d.stuck, d.top = true, nil })
	f.Until(func() bool { return !f.Sees("ann@x.com", "files", "f000") && !f.Sees("ann@x.com", "files", "f003") })
}

// The feed answers so slowly that no time is left. A file that went away while the service was
// stopped, which no feed tells, must be found all the same.
func TestTheComparisonIsNotStarved(t *testing.T) {
	d := newDisk(4)
	f := apptest.New(t, "disk", "files", "access", "principals")
	f.Run(d.reader(f), func() bool { return f.Tables()[0].Loaded })
	delete(d.files, "f002")
	d.lag, d.pages = 60*time.Millisecond, 1
	f.Run(d.reader(f), func() bool { return f.Row("files", "f002") == nil && f.Row("access", "files", "f002") == nil })
}

// The service stops right after the first rows were sent. One of the files goes away meanwhile, and
// the feed does not tell. Another one appears that the feed does not tell either.
func TestAFileGoesAwayAfterAStop(t *testing.T) {
	d := newDisk(6)
	f := apptest.New(t, "disk", "files", "access", "principals")
	f.Run(d.reader(f), func() bool { return f.Row("access", "files", "f003") != nil })
	delete(d.files, "f003")
	f.Run(d.reader(f), func() bool {
		return f.Tables()[0].Loaded && f.Row("files", "f003") == nil && f.Row("access", "files", "f003") == nil
	})
	d.files["f009"], d.readers["f009"] = Item{Key: "f009", ID: "f009", Name: "f009"}, []string{"team"}
	f.Run(d.reader(f), func() bool { return f.Row("files", "f009") != nil && f.Sees("ann@x.com", "files", "f009") })
}

// The console shows how many files have no text.
func TestFilesWithoutTextAreCounted(t *testing.T) {
	d := newDisk(4)
	for _, k := range []string{"f000", "f001"} {
		d.files[k] = Item{Key: k, ID: k, Name: k, MIME: "scan"}
	}
	f := apptest.New(t, "disk", "files", "access")
	count := func() map[string]int {
		var st state
		if _, err := f.State(&st); err != nil {
			t.Fatal(err)
		}
		return st.Texts
	}
	f.Run(d.reader(f), func() bool { return count()[doctext.NoText] == 2 && count()["files"] == 4 })
	if f.Row("files", "f000")["text_state"] != "no_text_found" {
		t.Error(f.Row("files", "f000"))
	}
	d.with(func() {
		delete(d.files, "f000")
		d.files["f001"] = Item{Key: "f001", ID: "f001", Name: "f001"}
		d.changes = []string{"f000", "f001"}
	})
	f.Run(d.reader(f), func() bool { return count()[doctext.NoText] == 0 && count()["files"] == 3 })
}

func TestAnEntryThatEndsByItself(t *testing.T) {
	d := newDisk(1)
	d.ends["f000"] = time.Now().Add(1500 * time.Millisecond)
	f := apptest.New(t, "disk", "files", "access", "principals")
	f.Run(d.reader(f), func() bool { return f.Sees("guest@x.com", "files", "f000") })
	f.Run(d.reader(f), func() bool { return !f.Sees("guest@x.com", "files", "f000") })
	if !f.Sees("ann@x.com", "files", "f000") {
		t.Error("the other entry ended too")
	}
}

// A service that reads pictures is named later, and does not answer at first. Rights go on.
func TestServicesReadWhatWasMissing(t *testing.T) {
	d := newDisk(30)
	for i := range 25 { // more than the source may fail in a row
		k := fmt.Sprintf("f%03d", i)
		d.files[k] = Item{Key: k, ID: k, Name: k, MIME: "scan"}
	}
	f := apptest.New(t, "disk", "files", "access", "principals")
	f.Run(d.reader(f), func() bool { return f.Tables()[0].Loaded && f.Row("files", "f000")["text_state"] == doctext.NoText })
	works := false
	with := func(ctx context.Context) error {
		return d.reader(f)(doctext.With(ctx, &doctext.Helpers{Mark: "one", PictureBy: "the service", Picture: func(context.Context, []byte, string) (string, error) {
			if !works {
				return "", errors.New("it is down")
			}
			return "seen", nil
		}}))
	}
	all := func(state, text string) func() bool {
		return func() bool {
			for i := range 25 {
				if r := f.Row("files", fmt.Sprintf("f%03d", i)); r["text_state"] != state || (text != "") != (r["text"] == text) {
					return false
				}
			}
			return true
		}
	}
	f.Run(with, all(doctext.ServiceFailed, ""))
	f.Run(with, func() bool {
		d.with(func() {
			if len(d.changes) == 0 {
				d.readers["f029"], d.changes = nil, []string{"f029"}
			}
		})
		return !f.Sees("ann@x.com", "files", "f029")
	})
	works = true
	f.Run(with, all(doctext.Read, "seen"))
	f.Run(d.reader(f), func() bool { return f.Row("files", "f000")["text"] == "seen" }) // switched off again: what was read stays
}
