// Package netsuite copies records of NetSuite with SuiteQL.
//
// Signed in as an integration with OAuth 2.0 client credentials and a certificate, never with a
// person's password. First load: the rows in the order of their ID, 1000 at a time, so that the
// limit of 100,000 rows of one question is not reached. Changes: by the date of the last change.
// Deleted rows are noticed when the IDs are listed again and compared.
// No rights per record are sent: the role of the integration decides what it reads.
package netsuite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const (
	schema  = "netsuite"
	overlap = 5 * time.Minute
	batch   = 1000
	layout  = "2006-01-02 15:04:05"
	inSQL   = "'YYYY-MM-DD HH24:MI:SS'"
	// The extra column that carries the date in a form that can be asked with again.
	changedAs = "fusion_changed"
	records   = "customer, vendor, item, transaction, employee"
)

var (
	// The host of an account. Tests use their own.
	hostOf  = func(account string) string { return "https://" + account + ".suitetalk.api.netsuite.com" }
	account = regexp.MustCompile(`^[A-Za-z0-9]+([_-][A-Za-z0-9]+)*$`)
	name    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,60}$`)
)

func init() { connect.RegisterSource("netsuite", open) }

type source struct {
	c, login *appkit.Client
	m        appkit.Mirror
	host     string
	changed  string // the column with the date of the last change, or ""
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	if err := s.Need("account", "client_id", "certificate_id", "private_key"); err != nil {
		return nil, err
	}
	if !account.MatchString(s.Str("account")) {
		return nil, connect.Fatal(errors.New("the account ID may only have letters, digits, _ and -"))
	}
	key, err := appkit.PrivateKey(s.Str("private_key"))
	if err != nil {
		return nil, err
	}
	// In host names a sandbox such as 1234567_SB1 is written 1234567-sb1.
	g := &source{c: appkit.NewClient("NetSuite", 4), login: appkit.NewClient("NetSuite sign-in", 1),
		host: hostOf(strings.ToLower(strings.ReplaceAll(s.Str("account"), "_", "-"))), changed: "lastmodifieddate"}
	if v := s.Str("changed_column"); v != "" {
		if g.changed = v; v == "none" {
			g.changed = ""
		} else if !name.MatchString(v) {
			return nil, connect.Fatal(errors.New("the column with the date of the last change is not a column name"))
		}
	}
	endpoint := g.host + "/services/rest/auth/oauth2/v1/token"
	clientID, certificate := s.Str("client_id"), s.Str("certificate_id")
	token := &appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		now := g.login.Time()
		assertion, err := appkit.SignedJWT(key, "PS256", map[string]any{"kid": certificate}, map[string]any{
			"iss": clientID, "scope": "rest_webservices", "aud": endpoint, "iat": now.Unix(), "exp": now.Add(50 * time.Minute).Unix()})
		if err != nil {
			return "", 0, connect.Fatal(errors.New("the private key cannot sign with PS256. NetSuite asks for an RSA key of 3072 or 4096 bits"))
		}
		granted, err := appkit.Grant(ctx, g.login, endpoint, url.Values{"grant_type": {"client_credentials"},
			"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {assertion}}, "", "")
		return granted.AccessToken, granted.Life(), err
	}}
	token.Use(g.c)
	g.m = appkit.Mirror{Schema: schema,
		Poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 60), 30, 3600)) * time.Second,
		Compare: time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 168)) * time.Hour}
	names := appkit.Words(strings.ToLower(s.Str("records")))
	if len(names) == 0 {
		names = appkit.Words(records)
	}
	for _, n := range names {
		if !name.MatchString(n) {
			return nil, connect.Fatal(fmt.Errorf("%q is not the name of a record type", n))
		}
		g.m.Kinds = append(g.m.Kinds, g.kind(n))
	}
	return g, nil
}

func (g *source) Close() error { g.c.Close(); g.login.Close(); return nil }

func (g *source) Check(ctx context.Context) error {
	_, err := g.m.Discover(ctx)
	return err
}

func (g *source) Discover(ctx context.Context) ([]connect.Table, error) { return g.m.Discover(ctx) }

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.m.Read(ctx, f) }

// query answers the first 1000 rows of a question.
func (g *source) query(ctx context.Context, sql string) ([]map[string]any, error) {
	var out struct {
		Items []map[string]any `json:"items"`
	}
	raw, err := json.Marshal(map[string]string{"q": sql})
	if err != nil {
		return nil, err
	}
	_, answer, err := g.c.Do(ctx, appkit.Req{Method: http.MethodPost,
		URL:    g.host + "/services/rest/query/v1/suiteql?limit=" + strconv.Itoa(batch),
		Header: http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}, "Prefer": {"transient"}}, Body: raw})
	if err != nil {
		return nil, err
	}
	if err := g.c.Decode(answer, &out); err != nil {
		return nil, err
	}
	for _, row := range out.Items {
		delete(row, "links")
	}
	return out.Items, nil
}

// keyset asks for all rows that the condition allows, in the order of their ID.
func (g *source) keyset(ctx context.Context, columns, table, where, after string, emit func(rows []map[string]any, last string) error) error {
	if after == "" {
		after = "-2147483648"
	}
	for {
		if _, err := strconv.ParseInt(after, 10, 64); err != nil {
			return errors.New("NetSuite answered with an ID that is not a whole number")
		}
		sql := "SELECT " + columns + " FROM " + table + " t WHERE " + where + "t.id > " + after + " ORDER BY t.id"
		rows, err := g.query(ctx, sql)
		if err != nil || len(rows) == 0 {
			return err
		}
		after = fmt.Sprint(rows[len(rows)-1]["id"])
		if err := emit(rows, after); err != nil || len(rows) < batch {
			return err
		}
	}
}

func (g *source) columns() string {
	if g.changed == "" {
		return "t.*"
	}
	return "t.*, TO_CHAR(t." + g.changed + ", " + inSQL + ") AS " + changedAs
}

func (g *source) kind(table string) *appkit.Kind {
	k := &appkit.Kind{Name: table, Keys: []string{"id"}, Resume: true, Columns: map[string]string{"id": connect.String}}
	k.All = func(ctx context.Context, page string, emit func([]map[string]any, string) error) (string, error) {
		return "", g.keyset(ctx, g.columns(), table, "", page, func(rows []map[string]any, last string) error {
			for _, row := range rows {
				delete(row, changedAs)
			}
			return emit(rows, last)
		})
	}
	k.IDs = func(ctx context.Context, emit func([]uint64) error) error {
		return g.keyset(ctx, "t.id", table, "", "", func(rows []map[string]any, _ string) error {
			ids := make([]uint64, 0, len(rows))
			for _, row := range rows {
				n, err := strconv.ParseUint(fmt.Sprint(row["id"]), 10, 64)
				if err != nil {
					return errors.New("NetSuite answered with an ID that is not a number")
				}
				ids = append(ids, n)
			}
			return emit(ids)
		})
	}
	if g.changed == "" { // only reading everything again shows changes
		k.IDs, k.Complete = nil, true
		return k
	}
	// The date is kept as NetSuite writes it, so that no time zone has to be guessed.
	k.Start = func(ctx context.Context) (string, error) {
		rows, err := g.query(ctx, "SELECT TO_CHAR(MAX(t."+g.changed+"), "+inSQL+") AS newest FROM "+table+" t")
		if err != nil || len(rows) == 0 || rows[0]["newest"] == nil {
			return "1970-01-01 00:00:00", err
		}
		return fmt.Sprint(rows[0]["newest"]), nil
	}
	k.Changes = func(ctx context.Context, mark string, c appkit.Changes) (string, error) {
		at, err := time.Parse(layout, mark)
		if err != nil {
			return "", appkit.ErrMarkGone
		}
		newest := mark
		where := "t." + g.changed + " >= TO_DATE('" + at.Add(-overlap).Format(layout) + "', " + inSQL + ") AND "
		err = g.keyset(ctx, g.columns(), table, where, "", func(rows []map[string]any, _ string) error {
			for _, row := range rows {
				if v, ok := row[changedAs].(string); ok && v > newest {
					newest = v
				}
				delete(row, changedAs)
				if err := c.Put(row); err != nil {
					return err
				}
			}
			return nil
		})
		return newest, err
	}
	return k
}
