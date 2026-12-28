package salesforce

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// job is a Bulk API 2.0 query job and how far its results were read.
type job struct {
	ID      string `json:"id,omitempty"`
	Locator string `json:"locator,omitempty"`
}

const perPage = 50000

// scan hands over every record of an object. With save it can go on after a restart. idle, if any,
// is called while Salesforce still prepares the answer, which can take many minutes.
func (g *source) scan(ctx context.Context, object string, fields []string, j *job, save, idle func() error, take func(record) error) error {
	soql := "SELECT " + strings.Join(fields, ",") + " FROM " + object
	if j == nil {
		j = &job{}
	}
	for again := false; ; again = true {
		if j.ID == "" {
			var made struct{ ID string }
			res, err := g.c.JSON(ctx, http.MethodPost, g.base+version+"/jobs/query", map[string]any{"operation": "query", "query": soql}, &made)
			if res != nil {
				g.budget.heard(res.Header)
			}
			if appkit.Status(err) == http.StatusBadRequest { // some objects are not open to the Bulk API
				return g.slowly(ctx, object, fields, take)
			}
			if err != nil {
				return err
			}
			if !isID(made.ID) {
				return errors.New("Salesforce gave no ID for a bulk query")
			}
			j.ID, j.Locator = made.ID, ""
			if save != nil {
				if err := save(); err != nil {
					return err
				}
			}
		}
		err := g.results(ctx, object, j, save, idle, take)
		if !again && (appkit.Status(err) == http.StatusNotFound || errors.Is(err, errAborted)) { // results are kept for some days only
			*j = job{}
			continue
		}
		if err == nil {
			_, _ = g.c.JSON(ctx, http.MethodDelete, g.base+version+"/jobs/query/"+j.ID, nil, nil) // it goes away by itself, too
			*j = job{}
		}
		return err
	}
}

var errAborted = errors.New("a bulk query of Salesforce was stopped before its end")

func (g *source) results(ctx context.Context, object string, j *job, save, idle func() error, take func(record) error) error {
	at := "/jobs/query/" + url.PathEscape(j.ID)
	for wait := 2 * time.Second; ; wait = min(wait*3/2, 30*time.Second) {
		var info struct{ State string }
		if err := g.get(ctx, at, &info); err != nil {
			return err
		}
		if info.State == "JobComplete" {
			break
		}
		if info.State == "Failed" || info.State == "Aborted" {
			return fmt.Errorf("%s: %w", object, errAborted)
		}
		for end := time.Now().Add(wait); time.Now().Before(end); {
			if err := appkit.Sleep(ctx, min(time.Second, time.Until(end))); err != nil {
				return err
			}
			if idle != nil {
				if err := idle(); err != nil {
					return err
				}
			}
		}
	}
	for {
		next, err := g.page(ctx, at, j.Locator, idle, take)
		if errors.Is(err, errBroken) { // rows that arrive twice are the same rows
			next, err = g.page(ctx, at, j.Locator, idle, take)
		}
		if err != nil {
			return err
		}
		if next == "null" {
			return nil
		}
		if j.Locator = next; save != nil {
			if err := save(); err != nil {
				return err
			}
		}
	}
}

var errBroken = errors.New("a part of a bulk result of Salesforce broke off")

// page reads one part of the results and makes sure that it is whole.
func (g *source) page(ctx context.Context, at, locator string, idle func() error, take func(record) error) (string, error) {
	ctx, stop := context.WithTimeout(ctx, 30*time.Minute)
	defer stop()
	q := url.Values{"maxRecords": {strconv.Itoa(perPage)}}
	if locator != "" {
		q.Set("locator", locator)
	}
	var res *http.Response
	ask := func(context.Context) (err error) { // with the outer ctx, which stays open while the rows are read
		res, err = g.c.Open(ctx, appkit.Req{Method: http.MethodGet, URL: g.base + version + at + "/results?" + q.Encode(), Header: http.Header{"Accept": {"text/csv"}}})
		return err
	}
	var err error
	if idle == nil {
		err = ask(ctx)
	} else {
		err = whilst(ctx, func(context.Context) error { return idle() }, ask)
	}
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	g.budget.heard(res.Header)
	next := res.Header.Get("Sforce-Locator")
	want, err := strconv.Atoi(res.Header.Get("Sforce-NumberOfRecords"))
	if err != nil || next == "" || next == locator {
		return "", errors.New("Salesforce did not say how a bulk result goes on")
	}
	rows := csv.NewReader(res.Body)
	rows.ReuseRecord = true
	first, err := rows.Read()
	if errors.Is(err, io.EOF) && want == 0 {
		return next, nil
	}
	if err != nil {
		return "", errBroken
	}
	names := append([]string(nil), first...)
	n := 0
	for ; ; n++ {
		values, err := rows.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", errBroken
		}
		r := make(record, len(names))
		for i, name := range names {
			r[name] = values[i]
		}
		if err := take(r); err != nil {
			return "", err
		}
	}
	if n != want {
		return "", errBroken
	}
	return next, nil
}

// slowly reads an object without the Bulk API.
func (g *source) slowly(ctx context.Context, object string, fields []string, take func(record) error) error {
	return g.query(ctx, "query", "SELECT Id FROM "+object, func(page []record) error {
		rows, err := g.fetch(ctx, object, ids(page), fields)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := take(r); err != nil {
				return err
			}
		}
		return nil
	})
}

func ids(rows []record) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r["Id"]
	}
	return out
}
