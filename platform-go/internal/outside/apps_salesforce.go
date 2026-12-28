package outside

// Salesforce. Records deleted with the Bulk API 2.0 operation hardDelete skip the Recycle Bin and can be removed
// for good at once: https://developer.salesforce.com/docs/platform/api-asynch/guide/create-job.html (with
// close-job, get-job-info and get-job-failed-results beside it). The login needs the permission "Bulk API Hard
// Delete", which is off unless an administrator grants it. SOQL compares an e-mail field without regard to case.

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

const salesforceAPI = "/services/data/v68.0"

var salesforceWait = 2 * time.Second // between two looks at a delete job

var (
	sfName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,79}$`) // of an object or a field
	sfID   = regexp.MustCompile(`^[A-Za-z0-9]{15}([A-Za-z0-9]{3})?$`)
)

type salesforce struct {
	base  string
	c     *appkit.Client
	items []item // object and the field with the e-mail address
	me    string
}

func openSalesforce(p *place) (app, error) {
	key, err := secret(p)
	if err != nil {
		return nil, err
	}
	if err := p.Settings.Need("url", "client_id"); err != nil {
		return nil, err
	}
	u, err := appkit.CheckURL(p.Settings.Str("url"))
	if err != nil {
		return nil, err
	}
	if len(p.Items) == 0 {
		return nil, errNoItems
	}
	for _, i := range p.Items {
		if !sfName.MatchString(i.Name) || !sfName.MatchString(i.Column) {
			return nil, fmt.Errorf("%q with %q is not the name of an object and a field of Salesforce", i.Name, i.Column)
		}
	}
	s := &salesforce{base: u.Scheme + "://" + u.Host, c: appkit.NewClient("Salesforce", 10), items: p.Items}
	client := p.Settings.Str("client_id")
	(&appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		got, err := appkit.Grant(ctx, s.c, s.base+"/services/oauth2/token",
			url.Values{"grant_type": {"client_credentials"}, "client_id": {client}, "client_secret": {key}}, "", "")
		if err == nil {
			s.me = path.Base(got.ID)
		}
		return got.AccessToken, got.Life(), err
	}}).Use(s.c)
	return s, nil
}

type sfRecords struct {
	Done    bool   `json:"done"`
	Next    string `json:"nextRecordsUrl"`
	Records []struct {
		ID      string `json:"Id"`
		Deleted bool   `json:"IsDeleted"`
	} `json:"records"`
}

// query reads with queryAll, which also shows what lies in the Recycle Bin.
func (s *salesforce) query(ctx context.Context, soql string, take func(id string, deleted bool)) error {
	at := salesforceAPI + "/queryAll?q=" + url.QueryEscape(soql)
	for pages := 0; at != ""; pages++ {
		var page sfRecords
		if pages > 100 || !strings.HasPrefix(at, "/services/data/") {
			return errors.New("Salesforce gave more pages than one person can have")
		}
		if err := s.c.Get(ctx, s.base+at, &page); err != nil {
			return err
		}
		for _, r := range page.Records {
			if !sfID.MatchString(r.ID) {
				return errors.New("Salesforce answered with something that is not a record id")
			}
			take(r.ID, r.Deleted)
		}
		at = page.Next
	}
	return nil
}

func soqlText(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

func (s *salesforce) check(ctx context.Context) error {
	// The first request signs in, which says who the login is.
	if err := s.query(ctx, "SELECT Id FROM "+s.items[0].Name+" LIMIT 1", func(string, bool) {}); err != nil {
		return err
	}
	if !sfID.MatchString(s.me) {
		return errors.New("Salesforce did not say which user the login belongs to")
	}
	may := false
	err := s.query(ctx, "SELECT Id FROM PermissionSetAssignment WHERE AssigneeId = "+soqlText(s.me)+
		" AND PermissionSet.PermissionsBulkApiHardDelete = true", func(string, bool) { may = true })
	if err != nil {
		return fmt.Errorf("the rights of the login cannot be read: %w", err)
	}
	if !may {
		return errors.New(`the user of this login has no "Bulk API Hard Delete" permission`)
	}
	for _, i := range s.items {
		if err := s.query(ctx, "SELECT Id FROM "+i.Name+" WHERE "+i.Column+" = 'nobody@example.invalid' LIMIT 1", func(string, bool) {}); err != nil {
			return fmt.Errorf("%s cannot be searched by %s: %w", i.Name, i.Column, err)
		}
	}
	return nil
}

func (s *salesforce) find(ctx context.Context, mails []string, k *kept) ([]found, error) {
	values := make([]string, len(mails))
	for n, m := range mails {
		values[n] = soqlText(m)
	}
	live, binned := map[string][]string{}, map[string][]string{}
	var names []string
	for _, i := range s.items {
		if !slices.Contains(names, i.Name) {
			names = append(names, i.Name)
		}
		err := s.query(ctx, "SELECT Id, IsDeleted FROM "+i.Name+" WHERE "+i.Column+" IN ("+strings.Join(values, ",")+")", func(id string, deleted bool) {
			switch {
			case !deleted:
				live[i.Name] = append(live[i.Name], id)
			case !slices.Contains(k.Gone[i.Name], id): // one that this product deleted may still be listed for a while
				binned[i.Name] = append(binned[i.Name], id)
			}
		})
		if err != nil {
			return nil, err
		}
	}
	var out []found
	for _, name := range names {
		if ids := unique(live[name]); len(ids) > 0 {
			out = append(out, found{name: name, how: "by e-mail address", ids: ids})
		}
		if ids := unique(binned[name]); len(ids) > 0 {
			out = append(out, found{name: name + " in the Recycle Bin", ids: ids,
				stuck: "Records of this person lie in the Recycle Bin of Salesforce. Delete them there for good, or wait until Salesforce empties it, then look again"})
		}
	}
	return out, nil
}

func unique(v []string) []string { slices.Sort(v); return slices.Compact(v) }

type sfJob struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Content string `json:"contentUrl"`
	Failed  int    `json:"numberRecordsFailed"`
	Message string `json:"errorMessage"`
}

func (s *salesforce) erase(ctx context.Context, object string, ids []string, _ *kept) ([]string, error) {
	jobs := s.base + salesforceAPI + "/jobs/ingest"
	var job sfJob
	// Once only: a repeated request would leave an open job behind.
	_, body, err := s.c.Do(ctx, appkit.Req{Method: http.MethodPost, URL: jobs, Tries: 1, Header: http.Header{"Content-Type": {"application/json"}},
		Body: []byte(`{"object":"` + object + `","operation":"hardDelete","contentType":"CSV","lineEnding":"LF"}`)})
	if err != nil {
		return nil, fmt.Errorf(`the delete job was refused (is "Bulk API Hard Delete" granted?): %w`, err)
	}
	if err := s.c.Decode(body, &job); err != nil || !sfID.MatchString(job.ID) {
		return nil, errors.New("Salesforce did not answer with a delete job")
	}
	one := jobs + "/" + job.ID
	if _, _, err := s.c.Do(ctx, appkit.Req{Method: http.MethodPut, URL: one + "/batches", Header: http.Header{"Content-Type": {"text/csv"}},
		Body: []byte("Id\n" + strings.Join(ids, "\n") + "\n")}); err != nil {
		return nil, err
	}
	if _, err := s.c.JSON(ctx, http.MethodPatch, one, obj{"state": "UploadComplete"}, nil); err != nil {
		return nil, err
	}
	for range 60 {
		if err := s.c.Get(ctx, one, &job); err != nil {
			return nil, err
		}
		switch job.State {
		case "JobComplete":
			return s.results(ctx, one, ids, job.Failed)
		case "Failed", "Aborted":
			return nil, fmt.Errorf("the delete job ended with the state %s", job.State)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(salesforceWait):
		}
	}
	return nil, errors.New("Salesforce has not finished the delete job yet. It is looked at again in a day")
}

// results takes the refused records out of the ids. Only the error codes are kept: the messages can name people.
func (s *salesforce) results(ctx context.Context, job string, ids []string, failed int) ([]string, error) {
	if failed == 0 {
		return ids, nil
	}
	_, body, err := s.c.Do(ctx, appkit.Req{Method: http.MethodGet, URL: job + "/failedResults/", Header: http.Header{"Accept": {"text/csv"}}})
	if err != nil {
		return nil, err
	}
	rows, err := csv.NewReader(strings.NewReader(string(body))).ReadAll()
	if err != nil || len(rows) < 2 {
		return nil, fmt.Errorf("Salesforce refused %d record(s) and the reasons could not be read", failed)
	}
	idAt, errorAt := slices.Index(rows[0], "sf__Id"), slices.Index(rows[0], "sf__Error")
	if idAt < 0 || errorAt < 0 {
		return nil, fmt.Errorf("Salesforce refused %d record(s) and the reasons could not be read", failed)
	}
	var refused, codes []string
	for _, row := range rows[1:] {
		refused = append(refused, row[idAt])
		code, _, _ := strings.Cut(row[errorAt], ":")
		if sfName.MatchString(code) {
			codes = append(codes, code)
		}
	}
	gone := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(refused, id) })
	return gone, fmt.Errorf("Salesforce refused %d record(s): %s", failed, strings.Join(unique(codes), ", "))
}

func (s *salesforce) after(context.Context, map[string][]string, *kept) []found { return nil }

func (s *salesforce) notes() []string {
	return []string{"Salesforce removes hard-deleted records at its own time and keeps its backups. Only the objects set up here are searched. " +
		"Records that Salesforce deletes together with these, their field history and texts that mention the person are not checked by this product."}
}

func (s *salesforce) close() { s.c.Close() }
