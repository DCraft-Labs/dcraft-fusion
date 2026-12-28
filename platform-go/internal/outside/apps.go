package outside

// Erasing a person in an application of another vendor, through that vendor's own interface. The person is
// found by e-mail address. Nothing is erased that a second person has not approved, record by record, and each
// place has a login of its own. What the vendor keeps is said in the notes, which stand in the certificate.
//
// The vendors' documentation each way follows is named at the top of its file. Notion, NetSuite and SAP have no
// way here: see privacy_apps.py for what the screen says about them.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/worker"
)

type obj = map[string]any

// kept is what one job tells the next one about the same person. The control plane stores it with the task and
// drops it when the task is done. It holds the vendor's record ids, never the person's value.
type kept struct {
	Seen  map[string][]string  `json:"seen,omitempty"`  // what the last look found, for the approval
	Gone  map[string][]string  `json:"gone,omitempty"`  // what has been deleted
	Asked map[string]time.Time `json:"asked,omitempty"` // accounts whose deletion was asked for, and when
	Job   string               `json:"job,omitempty"`   // of a redaction at Stripe
}

func (k *kept) gone(name string, ids []string) {
	if k.Gone == nil {
		k.Gone = map[string][]string{}
	}
	k.Gone[name] = append(k.Gone[name], ids...)
}

// found is one kind of record of the person in a vendor, or one thing the vendor has still to do.
type found struct {
	name, how string
	ids       []string
	later     *time.Time // when the vendor will have done it
	stuck     string     // why this product cannot remove it
}

func (f found) deletable() bool { return f.later == nil && f.stuck == "" && len(f.ids) > 0 }

func (f found) part() part {
	p := part{Name: f.name, How: f.how, Rows: int64(len(f.ids)), Effect: "delete", Stuck: f.stuck}
	if f.later != nil {
		p.Effect, p.Until = "expires", f.later
	}
	return p
}

// app is one vendor.
type app interface {
	check(ctx context.Context) error
	// find says what is there of the person now.
	find(ctx context.Context, mails []string, k *kept) ([]found, error)
	// erase removes records that find has returned under this name. gone are those the vendor has accepted,
	// also when err is not nil.
	erase(ctx context.Context, name string, ids []string, k *kept) (gone []string, err error)
	// after does what follows the deleting. approved is everything a second person has let go.
	after(ctx context.Context, approved map[string][]string, k *kept) []found
	// notes say what the vendor keeps, and what this way cannot see.
	notes() []string
	close()
}

type appSystem struct {
	p     *place
	a     app
	title string
	later time.Duration // the vendor only removes this long after it was asked to
}

var apps = map[string]struct {
	title string
	later time.Duration
	open  func(*place) (app, error)
}{
	"hubspot":    {"HubSpot", 0, openHubSpot},
	"stripe":     {"Stripe", 0, openStripe},
	"salesforce": {"Salesforce", 0, openSalesforce},
	"atlassian":  {"Atlassian", atlassianGrace, openAtlassian},
}

func openApp(p *place) (system, error) {
	of := apps[p.Way]
	a, err := of.open(p)
	if err != nil {
		return nil, worker.Permanent(err)
	}
	return &appSystem{p: p, a: a, title: of.title, later: of.later}, nil
}

// secret is the key, token or client secret of the place's own login.
func secret(p *place) (string, error) {
	v, _ := p.Settings["password"].(string)
	if strings.TrimSpace(v) == "" {
		return "", errors.New("this place has no login of its own. Set it up again")
	}
	return strings.TrimSpace(v), nil
}

func bearer(system string, perSecond float64, token string) *appkit.Client {
	c := appkit.NewClient(system, perSecond)
	c.Sign = func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
	return c
}

func (s *appSystem) Check(ctx context.Context) (*report, error) {
	if err := s.a.check(ctx); err != nil {
		return nil, appkit.Explain(err)
	}
	return &report{Parts: []part{}, Notes: append([]string{"Whether this login may really delete is seen at the first erasure."}, s.a.notes()...)}, nil
}

// mails are the e-mail addresses among the spellings of the person's value.
func mails(who erase.Person) []string {
	var out []string
	for _, v := range who.Values() {
		if at := strings.IndexByte(v, '@'); at > 0 && at < len(v)-1 && !strings.ContainsAny(v, " \t\r\n<>,;") {
			out = append(out, strings.ToLower(v))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *appSystem) look(ctx context.Context, who erase.Person) (*report, []found, error) {
	k := s.p.Kept
	r := &report{Parts: []part{}, Keep: &k}
	addresses := mails(who)
	if len(addresses) == 0 {
		r.Blocked = fmt.Sprintf("The request does not name the person by an e-mail address, and in %s a person is found by it. "+
			"Erase them there by hand and confirm it.", s.title)
		return r, nil, nil
	}
	all, err := s.a.find(ctx, addresses, r.Keep)
	if err != nil {
		return nil, nil, appkit.Explain(err)
	}
	r.Notes, r.Keep.Seen = s.a.notes(), map[string][]string{}
	for _, f := range all {
		r.add(f.part())
		if f.deletable() {
			r.Keep.Seen[f.name] = append(r.Keep.Seen[f.name], f.ids...)
		}
	}
	return r, all, nil
}

func (s *appSystem) Look(ctx context.Context, who erase.Person) (*report, error) {
	r, _, err := s.look(ctx, who)
	return r, err
}

// Erase removes what was approved. Failures are reported as parts, not as a failed job, so that what was
// already done is not forgotten.
func (s *appSystem) Erase(ctx context.Context, who erase.Person) (*report, error) {
	r, all, err := s.look(ctx, who)
	if err != nil || r.Blocked != "" {
		return r, err
	}
	approved := s.p.ApprovedIDs
	for _, f := range all {
		if f.deletable() && slices.ContainsFunc(f.ids, func(id string) bool { return !slices.Contains(approved[f.name], id) }) {
			r.Blocked = fmt.Sprintf("Since the approval %s shows %s of this person that nobody has approved. Nothing was erased. "+
				"Look at the new numbers and approve again", s.title, f.name)
			return r, nil
		}
	}
	k := r.Keep
	var done, rest []found
	for _, f := range all {
		if !f.deletable() {
			rest = append(rest, f)
			continue
		}
		gone, err := s.a.erase(ctx, f.name, f.ids, k)
		k.gone(f.name, gone)
		if len(gone) > 0 {
			d := found{name: f.name, how: f.how, ids: gone}
			if s.later > 0 {
				until := s.p.Now.Add(s.later)
				d.later = &until
			}
			done = append(done, d)
		}
		if err != nil {
			left := slices.DeleteFunc(slices.Clone(f.ids), func(id string) bool { return slices.Contains(gone, id) })
			done = append(done, found{name: f.name, how: f.how, ids: left, stuck: who.Hide(appkit.Explain(err)).Error()})
		}
	}
	more := s.a.after(ctx, approved, k)
	rest = slices.DeleteFunc(rest, func(f found) bool {
		return slices.ContainsFunc(more, func(m found) bool { return m.name == f.name })
	})
	r.Parts, r.Left = []part{}, 0
	for _, f := range append(append(done, rest...), more...) {
		r.add(f.part())
	}
	r.Notes = s.a.notes()
	return r, nil
}

func (s *appSystem) Close() error { s.a.close(); return nil }
