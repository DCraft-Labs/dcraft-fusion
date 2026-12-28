package entra

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/directory"
)

func init() {
	// In Entra many people may make groups, and two groups can have the same name, so rules name
	// groups by ID. Tokens of Entra hold the same IDs.
	directory.Register(directory.Kind{Name: "entra", NamesAreSafe: false, Open: func(s connect.Settings) (directory.System, error) {
		sys, err := newSystem(s)
		if err != nil {
			return nil, err
		}
		return sys, nil
	}})
}

// Login is how an app signs in at Microsoft.
type Login struct {
	Tenant, Client, Secret string
	Key                    *rsa.PrivateKey // instead of the secret
	Thumb                  string
	At                     string // the sign-in service, replaced in tests
}

// ReadLogin takes the settings tenant_id, client_id, auth, certificate, private_key and client_secret.
func ReadLogin(s connect.Settings) (*Login, error) {
	if err := s.Need("tenant_id", "client_id"); err != nil {
		return nil, err
	}
	l := &Login{Tenant: strings.ToLower(s.Str("tenant_id")), Client: s.Str("client_id"), At: "https://login.microsoftonline.com"}
	if _, err := uuid.Parse(l.Tenant); err != nil {
		return nil, connect.Fatal(errors.New("the tenant must be the directory ID, not a domain name"))
	}
	if s.Str("auth") == "client secret" {
		l.Secret = s.Str("client_secret")
		return l, s.Need("client_secret")
	}
	if err := s.Need("certificate", "private_key"); err != nil {
		return nil, err
	}
	var err error
	if l.Key, err = appkit.PrivateKey(s.Str("private_key")); err != nil {
		return nil, err
	}
	l.Thumb, err = appkit.Thumbprint(s.Str("certificate"))
	return l, err
}

// Connect makes a client that signs in for one system.
func (l *Login) Connect(name, scope string, perSecond float64) *appkit.Client {
	c := appkit.NewClient(name, perSecond)
	(&appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		at := l.At + "/" + l.Tenant + "/oauth2/v2.0/token"
		form := url.Values{"client_id": {l.Client}, "scope": {scope}, "grant_type": {"client_credentials"}}
		if l.Key == nil {
			form.Set("client_secret", l.Secret)
		} else {
			now := time.Now()
			jwt, err := appkit.SignedJWT(l.Key, "PS256", map[string]any{"x5t#S256": l.Thumb}, map[string]any{"aud": at, "iss": l.Client,
				"sub": l.Client, "jti": uuid.NewString(), "iat": now.Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(5 * time.Minute).Unix()})
			if err != nil {
				return "", 0, err
			}
			form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
			form.Set("client_assertion", jwt)
		}
		got, err := appkit.Grant(ctx, c, at, form, "", "")
		return got.AccessToken, got.Life(), err
	}}).Use(c)
	return c
}

// Follow reads one address of Graph, and refuses every other place: the request holds the token.
func Follow(ctx context.Context, c *appkit.Client, base, address string, h http.Header, out any) error {
	if !strings.HasPrefix(address, base+"/") {
		return errors.New("Microsoft Graph gave a link that leads somewhere else")
	}
	_, body, err := c.Do(ctx, appkit.Req{Method: http.MethodGet, URL: address, Header: h})
	if err != nil {
		return err
	}
	return c.Decode(body, out)
}

type system struct {
	login *Login
	graph *appkit.Client
	t     Tracker
}

func newSystem(s connect.Settings) (*system, error) {
	l, err := ReadLogin(s)
	if err != nil {
		return nil, err
	}
	g := &system{login: l, graph: l.Connect("Microsoft Graph", "https://graph.microsoft.com/.default", 15)}
	g.t.Base = "https://graph.microsoft.com/v1.0"
	g.t.Get = func(ctx context.Context, address string, out any) error {
		return Follow(ctx, g.graph, g.t.Base, address, nil, out)
	}
	return g, nil
}

func (g *system) Close() error { g.graph.Close(); return nil }

func (g *system) Check(ctx context.Context) error {
	for what, fields := range map[string]string{"users": "id,accountEnabled", "groups": "id,members"} {
		var out page
		if err := g.t.Get(ctx, g.t.Base+"/"+what+"/delta?$select="+fields, &out); err != nil {
			return fmt.Errorf("%s cannot be read: %w", what, err)
		}
	}
	return nil
}

func (g *system) Roster(ctx context.Context) (*directory.Roster, error) {
	if err := g.t.Update(ctx); err != nil {
		return nil, err
	}
	return roster(&g.t), nil
}

func roster(t *Tracker) *directory.Roster {
	out := &directory.Roster{Members: map[string][]string{}}
	for _, u := range t.Users {
		mail := u.Mail
		if mail == "" && u.UserType == "Member" {
			mail = u.UserPrincipalName // the name of a guest is not an address
		}
		out.People = append(out.People, directory.Person{ID: u.ID, Name: u.DisplayName, Email: mail, Login: u.UserPrincipalName, Active: u.Enabled()})
	}
	for _, one := range t.Groups {
		g := directory.Group{ID: one.ID, Name: one.DisplayName, About: one.Description}
		if one.Hidden() {
			g.Hidden = "Microsoft Entra keeps the members of this group hidden"
		}
		out.Groups = append(out.Groups, g)
		for id := range one.Members {
			out.Members[one.ID] = append(out.Members[one.ID], id)
		}
		slices.Sort(out.Members[one.ID])
	}
	slices.SortFunc(out.People, func(a, b directory.Person) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(out.Groups, func(a, b directory.Group) int { return strings.Compare(a.ID, b.ID) })
	return out
}
