package outside

// Atlassian (Jira and Confluence). Deleting a managed account, permanent after 14 days:
// https://developer.atlassian.com/cloud/admin/user-management/rest/api-group-lifecycle/ and
// https://developer.atlassian.com/cloud/admin/user-management/delete-managed-account/ (content that the person
// wrote stays). The managed accounts of an organisation, with their addresses:
// https://developer.atlassian.com/cloud/admin/organization/rest/api-group-users/
// Only an organisation admin's API key can do this; Forge and OAuth apps cannot.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

var atlassianBase = "https://api.atlassian.com" // another one in tests

const (
	atlassianGrace = 14 * 24 * time.Hour
	accounts       = "accounts"
	waiting        = "accounts waiting to be deleted"
	mostAccounts   = 2000 // pages
)

var orgID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

type atlassian struct {
	c   *appkit.Client
	org string
	now time.Time
}

func openAtlassian(p *place) (app, error) {
	key, err := secret(p)
	if err != nil {
		return nil, err
	}
	org := p.Settings.Str("org_id")
	if !orgID.MatchString(org) {
		return nil, errors.New("the organisation id is missing or is not one")
	}
	return &atlassian{c: bearer("Atlassian", 5, key), org: org, now: p.Now}, nil
}

type managed struct {
	Data []struct {
		ID    string `json:"account_id"`
		Email string `json:"email"`
	} `json:"data"`
	Links struct {
		Next string `json:"next"`
	} `json:"links"`
}

func (a *atlassian) users() string { return atlassianBase + "/admin/v1/orgs/" + a.org + "/users" }

func (a *atlassian) check(ctx context.Context) error {
	return a.c.Get(ctx, a.users(), &managed{})
}

// find reads the list of managed accounts: it has no search by address.
func (a *atlassian) find(ctx context.Context, mails []string, k *kept) ([]found, error) {
	var ids, pending []string
	var until time.Time
	at := a.users()
	for n := 0; at != ""; n++ {
		if n >= mostAccounts {
			return nil, errors.New("the organisation has more accounts than are searched")
		}
		var page managed
		if err := a.c.Get(ctx, at, &page); err != nil {
			return nil, err
		}
		for _, u := range page.Data {
			if !slices.Contains(mails, strings.ToLower(strings.TrimSpace(u.Email))) {
				continue
			}
			asked, ok := k.Asked[u.ID]
			if due := asked.Add(atlassianGrace); ok && a.now.Before(due.Add(24*time.Hour)) {
				pending = append(pending, u.ID)
				if due.After(until) {
					until = due
				}
				continue
			}
			ids = append(ids, u.ID)
		}
		switch next := page.Links.Next; {
		case next == "":
			at = ""
		case strings.HasPrefix(next, atlassianBase+"/"): // the key never goes to another host
			at = next
		case strings.Contains(next, "://"):
			return nil, errors.New("Atlassian pointed to another host for the next page")
		default:
			at = a.users() + "?cursor=" + url.QueryEscape(next)
		}
	}
	var out []found
	if len(ids) > 0 {
		out = append(out, found{name: accounts, how: "managed account with this address", ids: unique(ids)})
	}
	if len(pending) > 0 {
		out = append(out, found{name: waiting, ids: unique(pending), later: &until})
	}
	return out, nil
}

func (a *atlassian) erase(ctx context.Context, _ string, ids []string, k *kept) (gone []string, err error) {
	for _, id := range ids {
		_, err := a.c.JSON(ctx, http.MethodPost, atlassianBase+"/users/"+url.PathEscape(id)+"/manage/lifecycle/delete", nil, nil)
		if err != nil && appkit.Status(err) != http.StatusNotFound {
			return gone, err
		}
		if k.Asked == nil {
			k.Asked = map[string]time.Time{}
		}
		k.Asked[id] = a.now
		gone = append(gone, id)
	}
	return gone, nil
}

func (a *atlassian) after(context.Context, map[string][]string, *kept) []found { return nil }

func (a *atlassian) notes() []string {
	return []string{"Only accounts that your organisation manages (on its verified domains) are found. Portal-only customers of Jira Service Management are not.",
		"Atlassian deletes an account 14 days after it was asked to; until then an administrator can cancel it. What the person wrote in Jira and " +
			"Confluence stays, and so do personal details typed into issues, pages or apps of other makers.",
		"An account that single sign-on or user provisioning creates has to be removed there first, or it comes back."}
}

func (a *atlassian) close() { a.c.Close() }
