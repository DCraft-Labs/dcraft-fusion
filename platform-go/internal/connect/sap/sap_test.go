package sap

import (
	"context"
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

type M = apptest.M

const password = "canary-pass-31"

// fake is an OData service: $metadata, server-driven pages, delta links, deleted entries of
// version 4 as the OData standard writes them, 410 for a delta link that is too old.
type fake struct {
	t       *testing.T
	v2      bool
	mu      sync.Mutex
	rows    map[string]string // key to name
	changes []string          // keys, in the order of their change
	expired bool
}

func (f *fake) set(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "" {
		delete(f.rows, id)
	} else {
		f.rows[id] = name
	}
	f.changes = append(f.changes, id)
}

func (f *fake) entry(id string) M {
	m := M{"ID": id, "Name": f.rows[id], "Changed": "/Date(1700000000000)/", "Amount": "12.50"}
	if f.v2 {
		m["__metadata"] = M{"uri": "x"}
		m["to_Items"] = M{"__deferred": M{}}
	}
	return m
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, p, ok := r.BasicAuth(); !ok || u != "COMM_USER" || p != password {
		w.WriteHeader(401)
		return
	}
	version := "4.0"
	if f.v2 {
		version = "1.0"
	}
	switch r.URL.Path {
	case "/odata/$metadata":
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><edmx:Edmx xmlns:edmx="http://docs.oasis-open.org/odata/ns/edmx" Version="` + version +
			`"><edmx:DataServices><Schema Namespace="ns"><EntityType Name="PartnerType"><Key><PropertyRef Name="ID"/></Key>` +
			`<Property Name="ID" Type="Edm.String"/><Property Name="Name" Type="Edm.String"/><Property Name="Changed" Type="Edm.DateTime"/>` +
			`<Property Name="Amount" Type="Edm.Decimal"/></EntityType><EntityContainer Name="c"><EntitySet Name="Partner" EntityType="ns.PartnerType"/>` +
			`</EntityContainer></Schema></edmx:DataServices></edmx:Edmx>`))
		return
	case "/odata/Partner":
	default:
		w.WriteHeader(404)
		return
	}
	q := r.URL.Query()
	var list []M
	next, delta := "", ""
	if token := q.Get("!deltatoken") + q.Get("$deltatoken"); token != "" {
		if f.expired {
			f.expired = false
			w.WriteHeader(410)
			return
		}
		from, _ := strconv.Atoi(token)
		for _, id := range f.changes[from:] {
			switch {
			case f.rows[id] != "":
				list = append(list, f.entry(id))
			case f.v2:
				list = append(list, M{"ID": id, "__metadata": M{"uri": "x"}})
			default:
				list = append(list, M{"@odata.context": "$metadata#Partner/$deletedEntity", "id": "Partner('" + id + "')", "reason": "deleted"})
			}
		}
		delta = "Partner?%24deltatoken=" + strconv.Itoa(len(f.changes))
	} else {
		var ids []string
		for id := range f.rows {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		skip, _ := strconv.Atoi(q.Get("$skiptoken"))
		for _, id := range ids[skip:min(skip+2, len(ids))] {
			list = append(list, f.entry(id))
		}
		if skip+2 < len(ids) {
			next = "Partner?%24skiptoken=" + strconv.Itoa(skip+2)
		} else if strings.Contains(r.Header.Get("Prefer"), "odata.track-changes") {
			delta = "Partner?%24deltatoken=" + strconv.Itoa(len(f.changes))
		}
	}
	if list == nil {
		list = []M{}
	}
	if f.v2 {
		d := M{"results": list}
		if next != "" {
			d["__next"] = next
		}
		if delta != "" {
			d["__delta"] = delta
		}
		apptest.JSON(w, M{"d": d})
		return
	}
	out := M{"value": list}
	if next != "" {
		out["@odata.nextLink"] = next
	}
	if delta != "" {
		out["@odata.deltaLink"] = delta
	}
	apptest.JSON(w, out)
}

func start(t *testing.T, f *fake, secret string) *source {
	apptest.Local(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	opened, err := open(context.Background(), connect.Settings{"url": srv.URL + "/odata", "entity_sets": "Partner",
		"username": "COMM_USER", "password": secret})
	if err != nil {
		t.Fatal(err)
	}
	g := opened.(*source)
	sign := g.c.Sign
	g.c = appkit.NewClient("SAP", 100_000)
	g.c.Sign = sign
	g.m.Poll, g.m.Compare = 10*time.Millisecond, time.Hour
	t.Cleanup(func() { g.Close() })
	return g
}

func TestBothVersions(t *testing.T) {
	for _, v2 := range []bool{false, true} {
		t.Run("v2="+strconv.FormatBool(v2), func(t *testing.T) {
			f := &fake{t: t, v2: v2, rows: map[string]string{"1": "a", "2": "b", "3": "c", "O'K/x": "d", "5": "e"}}
			g := start(t, f, password)
			feed := apptest.New(t, schema, "Partner")
			stop := feed.Start(func(ctx context.Context) error { return g.read(ctx, feed) })
			defer stop()
			feed.Until(func() bool { return feed.Len("Partner") == 5 })
			row := feed.Row("Partner", "1")
			if row["Changed"] != "2023-11-14T22:13:20Z" || row["Amount"] != "12.50" || row["to_Items"] != nil || row["__metadata"] != nil {
				t.Fatalf("%v", row)
			}
			f.set("1", "changed")
			feed.Until(func() bool { return feed.Row("Partner", "1")["Name"] == "changed" })
			f.set("O'K/x", "")
			if !v2 {
				f.mu.Lock()
				f.changes[len(f.changes)-1] = "O''K/x" // as the address of the entry writes it
				f.mu.Unlock()
			}
			feed.Until(func() bool { return feed.Row("Partner", "O'K/x") == nil })
			// The delta link is too old: everything is read again and the delete is still found.
			f.mu.Lock()
			delete(f.rows, "3")
			f.expired = true
			f.mu.Unlock()
			feed.Until(func() bool { return feed.Row("Partner", "3") == nil && feed.Len("Partner") == 3 })
		})
	}
}

func TestLinksToAnotherHostAndWrongPassword(t *testing.T) {
	g := start(t, &fake{t: t, rows: map[string]string{}}, password+"x")
	err := g.Check(context.Background())
	if err == nil || strings.Contains(err.Error(), "canary") || !appkit.Lasting(err) {
		t.Fatalf("got %v", err)
	}
	if _, err := g.follow("https://elsewhere.example.com/x"); err == nil {
		t.Fatal("the login would go to another host")
	}
}

func TestDeltaLinksSwitchedOnLater(t *testing.T) {
	f := &fake{t: t, rows: map[string]string{"1": "a", "2": "b"}}
	g := start(t, f, password)
	feed := apptest.New(t, schema, "Partner")
	read := func(ctx context.Context) error { return g.read(ctx, feed) }
	g.deltas = false
	feed.Run(read, func() bool { return feed.Len("Partner") == 2 })
	g.deltas = true
	f.mu.Lock()
	delete(f.rows, "2")
	f.rows["1"] = "changed"
	f.mu.Unlock()
	feed.Run(read, func() bool { return feed.Len("Partner") == 1 && feed.Row("Partner", "1")["Name"] == "changed" })
}
