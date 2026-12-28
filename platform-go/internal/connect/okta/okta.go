// Package okta reads people, groups and memberships from Okta. After one complete reading it
// follows the System Log and asks again only for the people and groups that an event names.
// https://developer.okta.com/docs/reference/system-log-query/
package okta

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/directory"
)

func init() {
	// Groups made in Okta have names that no other of them has, and only administrators make them:
	// https://support.okta.com/help/s/article/How-Many-Groups-with-the-Same-Name-can-be-Created
	// https://help.okta.com/en-us/content/topics/security/administrators-admin-comparison.htm
	// Groups that an app brought along are different: in some apps everybody can make a group, with
	// any name. Those are listed without a name, see nameOf.
	directory.Register(directory.Kind{Name: "okta", NamesAreSafe: true, Open: func(s connect.Settings) (directory.System, error) {
		sys, err := newSystem(s)
		if err != nil {
			return nil, err // never a nil *system, which would not look like nil
		}
		return sys, nil
	}})
}

type system struct {
	api     *api
	compare time.Duration // between two complete readings

	life context.Context // ends with Close; the complete reading beside the changes uses it
	end  context.CancelFunc
	busy sync.WaitGroup

	mu    sync.Mutex // one Roster at a time
	st    *state
	out   *directory.Roster // the last answer, while it is still right
	place string            // where the System Log goes on
	seen  time.Time         // Okta's time when groups were last asked for changes
	queue map[look]due

	beside chan reading  // the complete reading that is running, or nil
	halt   func()        // ends it
	replay map[look]bool // what was looked at since it began
	next   time.Time     // when the next one begins
	failed int           // how many failed in a row

	later time.Duration // until the second look, shorter in tests
}

type reading struct {
	st  *state
	err error
}

func newSystem(s connect.Settings) (*system, error) {
	if err := s.Need("url"); err != nil {
		return nil, err
	}
	base, err := orgURL(s.Str("url"))
	if err != nil {
		return nil, connect.Fatal(fmt.Errorf("the address of Okta: %w", err))
	}
	a := newAPI(base)
	switch s.Str("auth") {
	case "", "private key":
		if err := s.Need("client_id", "private_key"); err != nil {
			return nil, err
		}
		key, err := appkit.PrivateKey(s.Str("private_key"))
		if err != nil {
			return nil, err
		}
		l := newLogin(base, s.Str("client_id"), s.Str("key_id"), key)
		a.c.Sign, a.c.Refused = l.sign, l.drop
	case "api token":
		if err := s.Need("api_token"); err != nil {
			return nil, err
		}
		token := s.Str("api_token")
		a.c.Sign = func(_ context.Context, r *http.Request) error {
			r.Header.Set("Authorization", "SSWS "+token)
			return nil
		}
	default:
		return nil, connect.Fatal(errors.New("auth has an unknown value"))
	}
	g := &system{api: a, compare: time.Duration(appkit.Between(s.Int("compare_hours", 1), 1, 168)) * time.Hour,
		queue: map[look]due{}, replay: map[look]bool{}, later: time.Minute}
	g.life, g.end = context.WithCancel(context.Background())
	return g, nil
}

// orgURL accepts the address of an organisation, also one with its own domain.
func orgURL(text string) (string, error) {
	u, err := appkit.CheckURL(text)
	if err != nil {
		return "", err
	}
	if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("enter only the first part, such as https://example.okta.com")
	}
	host := strings.ToLower(u.Host)
	if first, rest, _ := strings.Cut(host, "."); strings.HasSuffix(first, "-admin") && strings.HasPrefix(rest, "okta") {
		return "", errors.New("this is the address of the admin console. Leave out -admin")
	}
	return (&url.URL{Scheme: u.Scheme, Host: host}).String(), nil
}

func (g *system) Close() error {
	g.end()
	g.busy.Wait()
	g.api.c.Close()
	return nil
}

func (g *system) Check(ctx context.Context) error {
	if _, err := g.api.get(ctx, "/api/v1/users?limit=1", urgent, new([]user)); err != nil {
		return fmt.Errorf("people cannot be read: %w", err)
	}
	if err := g.api.whole(ctx); err != nil {
		return err
	}
	_, _, err := g.api.events(ctx, logStart(g.api.c.Time()))
	return err
}

// Roster returns everybody and every group as of now. The first call reads everything, which
// takes minutes in a large organisation, the next ones only what changed.
func (g *system) Roster(ctx context.Context) (*directory.Roster, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.st == nil {
		if err := g.start(ctx); err != nil {
			return nil, err
		}
	}
	if err := g.adopt(); err != nil {
		return nil, err
	}
	err := g.follow(ctx)
	if errors.Is(err, errPlace) {
		// Nobody knows what happened since, so everything is read again.
		g.st = nil
		if g.beside != nil {
			g.halt() // it does not know either what was missed
			g.beside = nil
		}
		if err = g.start(ctx); err == nil {
			err = g.follow(ctx)
		}
	}
	if err != nil {
		return nil, err // what is known is not up to date, so it is not handed out
	}
	g.compareBeside()
	if g.out == nil {
		g.out = g.st.roster()
	}
	return g.out, nil
}

// start reads everything. The place in the log is taken first: what happens during the reading
// is then found in the log.
func (g *system) start(ctx context.Context) error {
	if err := g.api.whole(ctx); err != nil {
		return err
	}
	began := g.api.c.Time()
	list, place, err := g.api.events(ctx, logStart(began))
	if err != nil {
		return err
	}
	st, err := g.api.everything(ctx, urgent)
	if err != nil {
		return err
	}
	g.st, g.out, g.place, g.seen, g.next = st, nil, place, began, time.Now().Add(g.compare)
	g.sort(list)
	return nil
}

// compareBeside reads everything again from time to time, in case an event was missed. It runs
// beside the changes, so that these are never late because of it.
func (g *system) compareBeside() {
	if g.beside != nil || time.Now().Before(g.next) || g.life.Err() != nil {
		return
	}
	done := make(chan reading, 1)
	ctx, halt := context.WithCancel(g.life)
	g.beside, g.halt, g.replay = done, halt, map[look]bool{}
	for l := range g.queue { // what waits now may be read before it is done
		g.replay[l] = true
	}
	g.busy.Go(func() {
		defer halt()
		var r reading
		r.err = appkit.Calm(func() (err error) {
			r.st, err = g.api.everything(ctx, patient)
			return err
		})()
		done <- r
	})
}

// adopt takes over a complete reading that has ended. It may hold older answers than we have,
// so everything that was looked at in the meantime is looked at again.
func (g *system) adopt() error {
	select {
	case r := <-g.beside: // blocks for ever when nil, so default is taken
		g.beside = nil
		if r.err != nil {
			g.failed++
			g.next = time.Now().Add(5 * time.Minute)
			if g.failed >= 3 || appkit.Lasting(r.err) || connect.IsFatal(r.err) {
				g.failed, g.next = 0, time.Now()
				return fmt.Errorf("everything could not be read again: %w", r.err)
			}
			return nil
		}
		g.st, g.out, g.failed, g.next = r.st, nil, 0, time.Now().Add(g.compare)
		for l := range g.replay {
			g.ask(l)
		}
	default:
	}
	return nil
}

// state is what is known. The answers of Roster share nothing with it that changes.
type state struct {
	people map[string]directory.Person
	groups map[string]*group
}

type group struct {
	name, about, kind string
	members           map[string]bool
	hidden            string
	stamp             string    // lastMembershipUpdated, as Okta told it before the members were read
	newest            string    // and as Okta told it last
	read              time.Time // when the members were read
}

// everyone says whether this is the group that Okta puts each person in by itself. Its members
// are the list of people, so they need not be read a second time.
// https://help.okta.com/oie/en-us/Content/topics/users-groups-profiles/usgp-group-types.htm
func (g *group) everyone() bool { return g.kind == "BUILT_IN" && g.name == "Everyone" }

func (st *state) roster() *directory.Roster {
	out := &directory.Roster{Members: map[string][]string{}}
	for _, p := range st.people {
		out.People = append(out.People, p)
	}
	slices.SortFunc(out.People, func(a, b directory.Person) int { return cmp.Compare(a.ID, b.ID) })
	names := st.names()
	for id, one := range st.groups {
		name, about := names[id], one.about
		if name == "" {
			about = strings.TrimSpace(one.name + "\n" + about)
		}
		out.Groups = append(out.Groups, directory.Group{ID: id, Name: name, About: about, Hidden: one.hidden})
		switch {
		case one.hidden != "":
		case one.everyone():
			for _, p := range out.People {
				out.Members[id] = append(out.Members[id], p.ID)
			}
		default:
			out.Members[id] = slices.Sorted(maps.Keys(one.members))
		}
	}
	slices.SortFunc(out.Groups, func(a, b directory.Group) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// names holds the names that access rules may use. A name stays out when the group came from an
// app, when two groups have it although Okta says that this cannot be, or when it is the ID of a
// group. Such groups can still be used by their ID, and their name is shown in "about".
func (st *state) names() map[string]string {
	plain := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	count, ids := map[string]int{}, map[string]bool{}
	for id, one := range st.groups {
		ids[plain(id)] = true
		if one.kind != "APP_GROUP" {
			count[plain(one.name)]++
		}
	}
	out := map[string]string{}
	for id, one := range st.groups {
		if n := plain(one.name); (one.kind == "OKTA_GROUP" || one.kind == "BUILT_IN") && count[n] == 1 && !ids[n] {
			out[id] = one.name
		}
	}
	return out
}
