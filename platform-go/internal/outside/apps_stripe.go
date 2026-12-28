package outside

// Stripe. Deleting a customer: https://docs.stripe.com/api/customers/delete (permanent; subscriptions are
// cancelled; charges and invoices stay). Customers by e-mail: https://docs.stripe.com/api/customers/list (the
// filter is case-sensitive) and https://docs.stripe.com/api/customers/search (":" is not). Redaction jobs:
// https://docs.stripe.com/privacy/redaction (public preview; a customer is deleted before it is redacted; no
// invoices; most charges only after 90 days; a job may take 30 days).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

var (
	stripeBase = "https://api.stripe.com" // another one in tests
	stripeWait = 3 * time.Second          // between two looks at a redaction job
)

const (
	redaction = "redaction job for Stripe's history"
	redacting = 30 * 24 * time.Hour // the longest a job takes, after Stripe
)

type stripe struct {
	c        *appkit.Client
	redact   bool
	noSearch bool
}

func openStripe(p *place) (app, error) {
	key, err := secret(p)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(key, "rk_") {
		return nil, errors.New("use a restricted key (it starts with rk_), never the secret key of the account")
	}
	return &stripe{c: bearer("Stripe", 20, key), redact: p.Settings.Bool("redaction", false)}, nil
}

func (s *stripe) check(ctx context.Context) error {
	if err := s.c.Get(ctx, stripeBase+"/v1/customers?limit=1", nil); err != nil {
		return err
	}
	if !s.redact {
		return nil
	}
	err := s.c.Get(ctx, stripeBase+"/v1/privacy/redaction_jobs?limit=1", nil)
	if err != nil {
		return fmt.Errorf("redaction jobs cannot be used with this key or account: %w", err)
	}
	return nil
}

type customers struct {
	Data []struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	} `json:"data"`
	More bool   `json:"has_more"`
	Next string `json:"next_page"`
}

func (s *stripe) find(ctx context.Context, mails []string, k *kept) ([]found, error) {
	var ids []string
	take := func(in *customers, mail string) {
		for _, c := range in.Data {
			if strings.EqualFold(strings.TrimSpace(c.Email), mail) {
				ids = append(ids, c.ID)
			}
		}
	}
	for _, mail := range mails {
		for after := ""; ; {
			var page customers
			q := url.Values{"email": {mail}, "limit": {"100"}}
			if after != "" {
				q.Set("starting_after", after)
			}
			if err := s.c.Get(ctx, stripeBase+"/v1/customers?"+q.Encode(), &page); err != nil {
				return nil, err
			}
			take(&page, mail)
			if !page.More || len(page.Data) == 0 {
				break
			}
			after = page.Data[len(page.Data)-1].ID
		}
		// The list is case-sensitive, the search is not. The search does not exist for merchants in India.
		query := `email:"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(mail) + `"`
		for next := ""; ; {
			var page customers
			q := url.Values{"query": {query}, "limit": {"100"}}
			if next != "" {
				q.Set("page", next)
			}
			err := s.c.Get(ctx, stripeBase+"/v1/customers/search?"+q.Encode(), &page)
			if status := appkit.Status(err); status == http.StatusBadRequest || status == http.StatusNotFound {
				s.noSearch = true
				break
			} else if err != nil {
				return nil, err
			}
			take(&page, mail)
			if !page.More || page.Next == "" {
				break
			}
			next = page.Next
		}
	}
	slices.Sort(ids)
	var out []found
	if ids = slices.Compact(ids); len(ids) > 0 {
		out = append(out, found{name: "customers", how: "by e-mail address", ids: ids})
	}
	if k.Job != "" {
		job, err := s.job(ctx, k.Job)
		if err != nil {
			return nil, err
		}
		if f := job.found(); f != nil {
			out = append(out, *f)
		}
	}
	return out, nil
}

type redactionJob struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Created int64  `json:"created"`
}

func (s *stripe) job(ctx context.Context, id string) (*redactionJob, error) {
	out := &redactionJob{}
	return out, s.c.Get(ctx, stripeBase+"/v1/privacy/redaction_jobs/"+url.PathEscape(id), out)
}

// found is nil when the job is done. Its one entry is the job itself.
func (j *redactionJob) found() *found {
	of := []string{j.ID}
	switch j.Status {
	case "succeeded":
		return nil
	case "redacting":
		until := time.Unix(j.Created, 0).UTC().Add(redacting)
		return &found{name: redaction, how: "running", ids: of, later: &until}
	}
	return &found{name: redaction, ids: of,
		stuck: fmt.Sprintf("The redaction job at Stripe has the status %q and has not started. It is tried again in a day", j.Status)}
}

func (s *stripe) erase(ctx context.Context, _ string, ids []string, _ *kept) (gone []string, err error) {
	for _, id := range ids {
		_, err := s.c.JSON(ctx, http.MethodDelete, stripeBase+"/v1/customers/"+url.PathEscape(id), nil, nil)
		if err != nil && appkit.Status(err) != http.StatusNotFound {
			return gone, err
		}
		gone = append(gone, id)
	}
	return gone, nil
}

// after starts, or takes up again, the redaction of the customers that are deleted.
func (s *stripe) after(ctx context.Context, approved map[string][]string, k *kept) []found {
	of := slices.Clone(approved["customers"])
	if !s.redact || len(of) == 0 {
		return nil
	}
	slices.Sort(of) // Stripe itself refuses to redact a customer that is not deleted
	failed := func(why string) []found {
		return []found{{name: redaction, ids: of[:1], stuck: why}}
	}
	job, err := s.start(ctx, of, k)
	if err != nil {
		return failed("The redaction job could not be run: " + appkit.Explain(err).Error())
	}
	switch job.Status {
	case "failed":
		return failed("Stripe refuses to redact: " + s.why(ctx, job.ID) + ". Most charges can be redacted only 90 days after they were made. It is tried again in a day")
	}
	if f := job.found(); f != nil {
		return []found{*f}
	}
	return nil
}

// start makes sure that there is a job, and runs it as soon as Stripe has checked it.
func (s *stripe) start(ctx context.Context, of []string, k *kept) (*redactionJob, error) {
	var job *redactionJob
	var err error
	if k.Job != "" {
		if job, err = s.job(ctx, k.Job); err != nil {
			return nil, err
		}
	}
	if job == nil || job.Status == "canceled" {
		form := url.Values{"validation_behavior": {"error"}}
		for _, id := range of {
			form.Add("objects[customers][]", id)
		}
		// The same key gives the same job when the answer was lost. No personal data is in it.
		once := sha256.Sum256([]byte(k.Job + "\n" + strings.Join(of, "\n")))
		if job, err = s.post(ctx, "/v1/privacy/redaction_jobs", form, "dcraft-"+hex.EncodeToString(once[:16])); err != nil {
			return nil, err
		}
		k.Job = job.ID
	} else if job.Status == "failed" { // what was in the way may be gone by now
		if job, err = s.post(ctx, "/v1/privacy/redaction_jobs/"+url.PathEscape(job.ID)+"/validate", nil, ""); err != nil {
			return nil, err
		}
	}
	for range 15 {
		switch job.Status {
		case "ready":
			return s.post(ctx, "/v1/privacy/redaction_jobs/"+url.PathEscape(job.ID)+"/run", nil, "")
		case "created", "validating":
		default:
			return job, nil
		}
		select {
		case <-ctx.Done():
			return job, ctx.Err()
		case <-time.After(stripeWait):
		}
		if job, err = s.job(ctx, job.ID); err != nil {
			return nil, err
		}
	}
	return job, nil
}

func (s *stripe) post(ctx context.Context, path string, form url.Values, once string) (*redactionJob, error) {
	r := appkit.Req{Method: http.MethodPost, URL: stripeBase + path, Body: []byte(form.Encode()),
		Header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}}
	if once != "" {
		r.Header.Set("Idempotency-Key", once)
	}
	_, body, err := s.c.Do(ctx, r)
	if err != nil {
		return nil, err
	}
	out := &redactionJob{}
	return out, s.c.Decode(body, out)
}

// why are the codes of what stands in the way. The messages are left out: they could name somebody.
func (s *stripe) why(ctx context.Context, id string) string {
	var out struct {
		Data []struct {
			Code string `json:"code"`
		} `json:"data"`
	}
	if err := s.c.Get(ctx, stripeBase+"/v1/privacy/redaction_jobs/"+url.PathEscape(id)+"/validation_errors", &out); err != nil {
		return "the reasons could not be read"
	}
	var codes []string
	for _, e := range out.Data {
		codes = append(codes, e.Code)
	}
	slices.Sort(codes)
	return strings.Join(slices.Compact(codes), ", ")
}

func (s *stripe) notes() []string {
	out := []string{"Stripe keeps the charges, invoices and events of a deleted customer, with the name and address that stand in them, " +
		"as far as its legal duties ask for it. Invoices cannot be redacted."}
	if !s.redact {
		out = append(out, "Stripe's redaction job is not switched on for this place, so those details stay.")
	}
	if s.noSearch {
		out = append(out, "Stripe's search is not available for this account, so a customer whose address is written with other capital letters is not found.")
	}
	return append(out, "Guest customers cannot be found through Stripe's API.")
}

func (s *stripe) close() { s.c.Close() }
