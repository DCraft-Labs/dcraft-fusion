// Package stripe copies the records of a Stripe account.
//
// Signed in with a restricted key, which can be given read rights only. First load: the lists.
// Changes and deletes: the events, which Stripe keeps for 30 days. After a longer pause a table is
// emptied and read again, because deletes can no longer be found.
// Stripe has no rights per record, so no rights are sent.
package stripe

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const (
	schema  = "stripe"
	overlap = 5 * time.Minute
	// Events live 30 days. A mark this old may already miss some.
	tooOld  = 29 * 24 * time.Hour
	objects = "customers, products, prices, subscriptions, invoices, charges, refunds"
)

var base = "https://api.stripe.com" // tests use their own

type table struct {
	object string   // data.object.object in events
	events []string // the event types that tell about it
}

var tables = map[string]table{
	"customers":       {"customer", []string{"customer.*"}},
	"products":        {"product", []string{"product.*"}},
	"prices":          {"price", []string{"price.*"}},
	"subscriptions":   {"subscription", []string{"customer.subscription.*"}},
	"invoices":        {"invoice", []string{"invoice.*"}},
	"charges":         {"charge", []string{"charge.*"}},
	"refunds":         {"refund", []string{"refund.*", "charge.refund.updated"}},
	"payment_intents": {"payment_intent", []string{"payment_intent.*"}},
	"disputes":        {"dispute", []string{"charge.dispute.*"}},
	"coupons":         {"coupon", []string{"coupon.*"}},
}

func init() { connect.RegisterSource("stripe", open) }

type source struct {
	c *appkit.Client
	m appkit.Mirror
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	if err := s.Need("api_key"); err != nil {
		return nil, err
	}
	key := s.Str("api_key")
	if !strings.HasPrefix(key, "rk_") {
		return nil, connect.Fatal(fmt.Errorf("use a restricted key (it starts with rk_) that can only read. A secret key could move money"))
	}
	names := appkit.Words(s.Str("objects"))
	if len(names) == 0 {
		names = appkit.Words(objects)
	}
	// Stripe allows 25 requests in one second to one address, 100 in all.
	g := &source{c: appkit.NewClient("Stripe", 20)}
	g.c.Sign = func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer "+key)
		return nil
	}
	g.m = appkit.Mirror{Schema: schema,
		Poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 60), 10, 3600)) * time.Second,
		Compare: 24 * time.Hour}
	for _, name := range names {
		t, ok := tables[name]
		if !ok {
			return nil, connect.Fatal(fmt.Errorf("%q is not a table of this source", name))
		}
		g.m.Kinds = append(g.m.Kinds, g.kind(name, t))
	}
	return g, nil
}

func (g *source) Close() error { g.c.Close(); return nil }

func (g *source) Check(ctx context.Context) error {
	if _, err := g.m.Discover(ctx); err != nil {
		return err
	}
	// Without the events nothing after the first load would be seen.
	var p list
	return appkit.Explain(g.c.Get(ctx, base+"/v1/events?limit=1", &p))
}

func (g *source) Discover(ctx context.Context) ([]connect.Table, error) { return g.m.Discover(ctx) }

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.m.Read(ctx, f) }

type list struct {
	Data    []map[string]any `json:"data"`
	HasMore bool             `json:"has_more"`
}

func (g *source) pages(ctx context.Context, path string, q url.Values, after string, emit func(rows []map[string]any, next string) error) error {
	q.Set("limit", "100")
	for {
		if after != "" {
			q.Set("starting_after", after)
		}
		var p list
		if err := g.c.Get(ctx, base+path+"?"+q.Encode(), &p); err != nil {
			return err
		}
		after = ""
		if p.HasMore && len(p.Data) > 0 {
			after, _ = p.Data[len(p.Data)-1]["id"].(string)
		}
		if err := emit(p.Data, after); err != nil || after == "" {
			return err
		}
	}
}

func (g *source) kind(name string, t table) *appkit.Kind {
	return &appkit.Kind{Name: name, Keys: []string{"id"}, Resume: true,
		Columns: map[string]string{"id": connect.String, "object": connect.String, "created": connect.Long},
		Start: func(context.Context) (string, error) {
			return strconv.FormatInt(g.c.Time().Add(-overlap).Unix(), 10), nil
		},
		All: func(ctx context.Context, page string, emit func([]map[string]any, string) error) (string, error) {
			q := url.Values{}
			if t.object == "subscription" {
				q.Set("status", "all") // without it, ended subscriptions are left out
			}
			return "", g.pages(ctx, "/v1/"+name, q, page, emit)
		},
		Changes: func(ctx context.Context, mark string, c appkit.Changes) (string, error) {
			since, err := strconv.ParseInt(mark, 10, 64)
			now := g.c.Time()
			if err != nil || now.Sub(time.Unix(since, 0)) > tooOld {
				return "", appkit.ErrMarkGone
			}
			return strconv.FormatInt(now.Add(-overlap).Unix(), 10), g.events(ctx, t, mark, c)
		},
	}
}

// events gives the newest state of what changed. Stripe lists the newest event first, so the
// first one of a record counts.
func (g *source) events(ctx context.Context, t table, since string, c appkit.Changes) error {
	seen := map[string]bool{}
	for _, kind := range t.events {
		q := url.Values{"type": {kind}, "created[gte]": {since}}
		err := g.pages(ctx, "/v1/events", q, "", func(events []map[string]any, _ string) error {
			for _, e := range events {
				data, _ := e["data"].(map[string]any)
				row, _ := data["object"].(map[string]any)
				if object, _ := row["object"].(string); object != t.object {
					continue
				}
				id, _ := row["id"].(string)
				if id == "" || seen[id] {
					continue // an invoice that is not created yet has no ID
				}
				seen[id] = true
				name, _ := e["type"].(string)
				var err error
				// An ended subscription stays in the list, with its new status.
				if strings.HasSuffix(name, ".deleted") && t.object != "subscription" {
					err = c.Delete(map[string]any{"id": id})
				} else {
					err = c.Put(row)
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
