// Package salesforce reads records and who may see them from Salesforce. The first load uses
// Bulk API 2.0; changes are found by SystemModstamp and deletes with "Get Deleted".
// https://developer.salesforce.com/docs/atlas.en-us.api_rest.meta/api_rest
package salesforce

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const (
	schema  = "salesforce"
	version = "/services/data/v68.0"
	most    = 200 // objects
)

var perSecond = 10.0 // requests, more in tests

func init() { connect.RegisterSource("salesforce", open) }

var usual = []string{"Account", "Campaign", "Case", "CaseComment", "Contact", "Contract", "Event", "Lead", "Opportunity",
	"OpportunityLineItem", "Order", "Product2", "Task"}

type source struct {
	base    string // of the organisation
	chosen  []string
	poll    time.Duration
	rights  time.Duration // between two readings of all sharing
	people  time.Duration // between two readings of people and rules
	budget  budget
	c       *appkit.Client
	mu      sync.Mutex
	me, org string // the user of the login, and the organisation
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	g, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return g, nil
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("url", "client_id", "client_secret"); err != nil {
		return nil, err
	}
	u, err := appkit.CheckURL(s.Str("url"))
	if err != nil {
		return nil, connect.Fatal(err)
	}
	g := &source{base: u.Scheme + "://" + u.Host, chosen: appkit.Words(s.Str("objects")),
		poll:   time.Duration(appkit.Between(s.Int("poll_seconds", 30), 10, 86400)) * time.Second,
		rights: time.Duration(appkit.Between(s.Int("rights_hours", 6), 1, 168)) * time.Hour,
		people: peopleEvery(s),
		budget: budget{share: float64(appkit.Between(s.Int("api_percent", 40), 1, 100)) / 100},
		c:      appkit.NewClient("Salesforce", perSecond)}
	g.c.Busy = func(status int, body []byte) bool {
		return status == http.StatusForbidden && bytes.Contains(body, []byte(`"REQUEST_LIMIT_EXCEEDED"`))
	}
	(&appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		got, err := appkit.Grant(ctx, g.c, g.base+"/services/oauth2/token", url.Values{"grant_type": {"client_credentials"},
			"client_id": {s.Str("client_id")}, "client_secret": {s.Str("client_secret")}}, "", "")
		if err == nil {
			g.mu.Lock()
			g.me, g.org = path.Base(got.ID), path.Base(path.Dir(got.ID))
			g.mu.Unlock()
		}
		return got.AccessToken, got.Life(), err
	}}).Use(g.c)
	sign := g.c.Sign
	g.c.Sign = func(ctx context.Context, r *http.Request) error { // called for each request that counts
		g.budget.spend()
		return sign(ctx, r)
	}
	return g, nil
}

// peopleEvery is how often people and rules are read. The people_minutes of older versions is
// ignored: it was stored as 30 also when nobody chose it, and the screen no longer shows it.
func peopleEvery(s connect.Settings) time.Duration {
	return time.Duration(appkit.Between(s.Int("people_seconds", 60), 30, 3600)) * time.Second
}

func (g *source) Close() error { g.c.Close(); return nil }

func (g *source) get(ctx context.Context, address string, out any) error {
	return g.fetchJSON(ctx, version+address, out)
}

func (g *source) fetchJSON(ctx context.Context, address string, out any) error {
	res, err := g.c.JSON(ctx, http.MethodGet, g.base+address, nil, out)
	if res != nil {
		g.budget.heard(res.Header)
	}
	return err
}

func (g *source) Check(ctx context.Context) error { return appkit.Explain(g.check(ctx)) }

func (g *source) check(ctx context.Context) error {
	objects, err := g.objects(ctx)
	if err != nil {
		return err
	}
	if len(objects) == 0 {
		return connect.Fatal(errors.New("this login may read none of the chosen objects"))
	}
	return g.seesAll(ctx)
}

// seesAll makes sure that the login sees every record. Otherwise a record that is withdrawn from
// the login itself would stay at the destination, and shares would be missing.
func (g *source) seesAll(ctx context.Context) error {
	g.mu.Lock()
	me := g.me
	g.mu.Unlock()
	if !isID(me) {
		return errors.New("Salesforce did not say which user the login belongs to")
	}
	found := false
	err := g.query(ctx, "query", "SELECT Id FROM PermissionSetAssignment WHERE AssigneeId = '"+me+"' AND IsActive = true AND PermissionSet.PermissionsViewAllData = true",
		func([]record) error { found = true; return nil })
	if err != nil {
		return fmt.Errorf("the rights of the login cannot be read: %w", err)
	}
	if !found {
		return connect.Fatal(errors.New("the user of this login needs the permission \"View All Data\", or records and shares would be missing without notice"))
	}
	return nil
}

func (g *source) Discover(ctx context.Context) ([]connect.Table, error) {
	objects, err := g.objects(ctx)
	if err != nil {
		return nil, appkit.Explain(err)
	}
	out := []connect.Table{appkit.AccessLayout(schema), appkit.PrincipalsLayout(schema)}
	for _, o := range objects {
		out = append(out, o.table())
	}
	return out, nil
}

// objects reads the layout of the chosen objects, or of the usual ones and all custom ones.
func (g *source) objects(ctx context.Context) ([]*object, error) {
	var all struct {
		SObjects []struct {
			Name                                            string
			Queryable, Replicateable, Custom, CustomSetting bool
		}
	}
	if err := g.get(ctx, "/sobjects", &all); err != nil {
		return nil, err
	}
	known, shares := map[string]string{}, map[string]bool{}
	var names []string
	for _, o := range all.SObjects {
		shares[o.Name] = o.Queryable
		if !o.Queryable || !o.Replicateable || o.CustomSetting {
			continue
		}
		known[strings.ToLower(o.Name)] = o.Name
		if len(g.chosen) == 0 && (slices.Contains(usual, o.Name) || o.Custom && strings.HasSuffix(o.Name, "__c")) {
			names = append(names, o.Name)
		}
	}
	for _, want := range g.chosen {
		name := known[strings.ToLower(want)]
		if name == "" {
			return nil, connect.Fatal(fmt.Errorf("the object %.80q does not exist, or this login cannot read it and its deletes", want))
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if len(names) > most {
		return nil, connect.Fatal(fmt.Errorf("there are %d objects. Choose at most %d of them", len(names), most))
	}
	out := make([]*object, len(names))
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(8)
	for i, name := range names {
		eg.Go(appkit.Calm(func() error {
			var err error
			out[i], err = g.describe(ectx, name)
			if err == nil {
				out[i].shares = shares[out[i].shareName()]
			}
			return err
		}))
	}
	return out, eg.Wait()
}
