package google_drive

import (
	"context"
	"net/url"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

type right struct {
	ID, Type, Role, EmailAddress, Domain, View string
	AllowFileDiscovery, Deleted                bool
	ExpirationTime                             *time.Time
}

func userID(mail string) string  { return "google/user/" + strings.ToLower(mail) }
func groupID(mail string) string { return "google/group/" + strings.ToLower(mail) }

// Rights reads who may see a file, inherited rights included.
func (g *source) Rights(ctx context.Context, it docstore.Item) (appkit.Access, error) {
	list, _ := it.Extra.([]right)
	if len(list) == 0 { // Google fills it only for files outside shared drives that we may share
		c, _ := g.where(it.Drive)
		for page := ""; ; {
			q := url.Values{"supportsAllDrives": {"true"}, "pageSize": {"100"}, "fields": {"nextPageToken,permissions(" + rightFields + ")"}}
			if page != "" {
				q.Set("pageToken", page)
			}
			var out struct {
				Next        string `json:"nextPageToken"`
				Permissions []right
			}
			if err := c.Get(ctx, g.drive+"/files/"+url.PathEscape(it.ID)+"/permissions?"+q.Encode(), &out); err != nil {
				return appkit.Access{}, err
			}
			list = append(list, out.Permissions...)
			if page = out.Next; page == "" {
				break
			}
		}
	}
	return access(list, time.Now()), nil
}

func access(list []right, now time.Time) appkit.Access {
	out := appkit.Access{State: appkit.Known}
	unclear := func() {
		out.State, out.Note = appkit.Partly, "one entry could not be read and was left out"
	}
	for _, r := range list {
		// view "metadata": the person sees the name of a folder with limited access but cannot open
		// it. view "published": only a published copy.
		if r.Deleted || r.View != "" || r.ExpirationTime != nil && !r.ExpirationTime.After(now) {
			continue
		}
		if r.ExpirationTime != nil {
			out.Ends(*r.ExpirationTime)
		}
		switch r.Type {
		case "user", "group":
			switch {
			case r.EmailAddress == "":
				unclear()
			case r.Type == "user":
				out.Readers = append(out.Readers, userID(r.EmailAddress))
			default:
				out.Readers = append(out.Readers, groupID(r.EmailAddress))
			}
		case "domain":
			switch {
			case r.Domain == "":
				unclear()
			case r.AllowFileDiscovery:
				out.Readers = append(out.Readers, "google/domain/"+strings.ToLower(r.Domain))
			default: // whoever has the link and is in the domain
				out.Readers = append(out.Readers, "google/domain-link/"+strings.ToLower(r.Domain))
			}
		case "anyone":
			if r.AllowFileDiscovery {
				out.Readers = append(out.Readers, appkit.Anyone)
			} else {
				out.Readers = append(out.Readers, appkit.LinkOnly)
			}
		default:
			unclear()
		}
	}
	return out
}
