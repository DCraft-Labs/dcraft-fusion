package directory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
	"dcraft/platform/internal/cp"
)

type M = apptest.M

type office struct {
	mu   sync.Mutex
	r    Roster
	fail error
}

func (o *office) Check(context.Context) error { return nil }
func (o *office) Close() error                { return nil }
func (o *office) Roster(context.Context) (*Roster, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	r := o.r
	r.Members = map[string][]string{}
	for k, v := range o.r.Members {
		r.Members[k] = slices.Clone(v)
	}
	return &r, o.fail
}
func (o *office) with(f func()) { o.mu.Lock(); defer o.mu.Unlock(); f() }

func newOffice() *office {
	on := func(id string) Person { return Person{ID: id, Email: strings.ToUpper(id) + "@x.com", Active: true} }
	return &office{r: Roster{People: []Person{on("ann"), on("bob"), {ID: "left", Email: "left@x.com"}},
		Groups:  []Group{{ID: "G1", Name: "Sales"}, {ID: "G2", Name: "All Staff"}, {ID: "G3", Name: "Secret", Hidden: "not allowed"}},
		Members: map[string][]string{"G1": {"ann", "left"}, "G2": {"G1", "bob"}, "G3": {"bob"}}}}
}

func TestTables(t *testing.T) {
	o := newOffice()
	f := apptest.New(t, "office", "people", "groups", "members")
	read := func(ctx context.Context) error {
		s := &source{kind: Kind{Name: "office"}, sys: o, every: 10 * time.Millisecond}
		return s.read(ctx, f)
	}
	f.Run(read, func() bool { return f.Tables()[2].Loaded })
	if f.Len("people") != 3 || f.Len("groups") != 3 || f.Len("members") != 3 {
		t.Fatal(f.Dump())
	}
	if f.Row("members", "G1", "ann")["direct"] != true || f.Row("members", "G2", "ann")["direct"] != false || f.Row("members", "G3", "bob") != nil {
		t.Error(f.Dump())
	}
	// Ann leaves while the service is stopped.
	o.with(func() { o.r.Members["G1"] = nil })
	f.Run(read, func() bool { return f.Len("members") == 1 && f.Row("members", "G2", "bob") != nil })
	// Ann is now directly in the outer group, a group goes, and an account goes.
	o.with(func() {
		o.r.Members["G2"], o.r.Groups, o.r.People = []string{"ann", "bob"}, o.r.Groups[:2], o.r.People[:2]
	})
	f.Run(read, func() bool {
		return f.Row("members", "G2", "ann")["direct"] == true && f.Row("groups", "G3") == nil && f.Row("people", "left") == nil
	})
}

// The control plane gets who left first, only what changed, and everything after a start.
func TestPush(t *testing.T) {
	o := newOffice()
	kinds["office"] = Kind{Name: "office", NamesAreSafe: true, Open: func(connect.Settings) (System, error) { return o, nil }}
	defer delete(kinds, "office")
	var mu sync.Mutex
	kept, calls, failed := map[string][]string{}, []string{}, ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var in struct {
			Gone   []string
			People []member
			Whole  bool
			Reason string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal/directories"); path {
		case "":
			apptest.JSON(w, []M{{"source_id": "s", "connector_type": "office", "settings": M{"poll_seconds": 10}}})
			return
		case "/s/people":
			for _, id := range in.Gone {
				delete(kept, id)
				calls = append(calls, "gone "+id)
			}
			for _, p := range in.People {
				kept[p.Email] = p.Groups
				calls = append(calls, "put "+p.ID)
			}
		case "/s/done":
			calls = append(calls, map[bool]string{true: "whole", false: "part"}[in.Whole])
		case "/s/failed":
			failed = in.Reason
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go Run(ctx, cp.New(server.URL, "t"))
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			mu.Lock()
			good := ok()
			mu.Unlock()
			if good {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("%s: %v %v %s", what, kept, calls, failed)
			}
		}
	}
	wait("first", func() bool { return slices.Contains(calls, "whole") })
	if got := kept["ann@x.com"]; !slices.Equal(got, []string{"all staff", "g1", "g2", "sales"}) || len(kept) != 2 {
		t.Fatal(kept)
	}
	// One round by hand instead of waiting for the next one.
	sums := map[string]uint64{"ann": 1, "bob": 2, "eve": 3}
	mu.Lock()
	calls = nil
	mu.Unlock()
	r, _ := o.Roster(ctx)
	if _, err := push(ctx, lease{cp.New(server.URL, "t"), "s", "by hand"}, kinds["office"], r, sums, time.Now(), &appkit.Pulse{}); err != nil || calls[0] != "gone eve" || calls[len(calls)-1] != "part" {
		t.Fatal(err, calls)
	}
	stop()

	o.with(func() { o.fail = errors.New("the key is not valid any more") })
	again, stop2 := context.WithCancel(context.Background())
	defer stop2()
	go Run(again, cp.New(server.URL, "t"))
	wait("failure", func() bool { return strings.Contains(failed, "not valid") })
}

// Two services read the same directory. Only one of them may write; when it ends, or loses its
// right, the other one goes on, and nothing of that is a failure. A panic is one.
func TestTwoAtOnce(t *testing.T) {
	signs, pause = 5*time.Millisecond, 5*time.Millisecond
	defer func() { signs, pause = 15*time.Second, 10*time.Second }()
	var mu sync.Mutex
	holder, wrote, failed, broken := "", map[string]int{}, "", false
	o := newOffice()
	kinds["office"] = Kind{Name: "office", Open: func(connect.Settings) (System, error) {
		mu.Lock()
		defer mu.Unlock()
		if broken {
			panic("a mistake in the connector")
		}
		return o, nil
	}}
	defer delete(kinds, "office")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var in struct{ Run, Reason string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal/directories")
		if path == "" {
			apptest.JSON(w, []M{{"source_id": "s", "connector_type": "office", "settings": M{}}})
			return
		}
		if path == "/s/hold" && holder == "" {
			holder = in.Run
		}
		if holder != in.Run {
			w.WriteHeader(http.StatusConflict)
			return
		}
		switch path {
		case "/s/people":
			wrote[in.Run]++
		case "/s/release":
			holder = ""
		case "/s/failed":
			failed = in.Reason
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
			mu.Lock()
			good := ok()
			mu.Unlock()
			if good {
				return
			}
			if time.Now().After(end) {
				t.Fatal(what, wrote, failed)
			}
		}
	}
	start := func() (end func()) {
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { Run(ctx, cp.New(server.URL, "t")); close(done) }()
		return func() {
			stop()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("it did not end with its context")
			}
		}
	}
	first := start()
	wait("the first", func() bool { return len(wrote) == 1 })
	second := start()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(wrote) != 1 {
		t.Error("both wrote", wrote)
	}
	mu.Unlock()
	first()
	wait("the second", func() bool { return len(wrote) == 2 })
	mu.Lock()
	holder = "somebody else"
	mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if failed != "" {
		t.Error("waiting for another one was called a failure:", failed)
	}
	holder, broken = "", true
	mu.Unlock()
	wait("the panic is reported", func() bool { return failed != "" })
	second()
}

func TestNamesThatAnybodyCanChoose(t *testing.T) {
	o := newOffice()
	for _, m := range o.r.members(Kind{NamesAreSafe: false}) {
		if m.ID == "ann" && !slices.Equal(m.Groups, []string{"g1", "g2"}) {
			t.Errorf("a group gives a right by its name: %v", m.Groups)
		}
	}
}
