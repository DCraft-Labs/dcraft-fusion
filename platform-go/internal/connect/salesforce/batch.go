package salesforce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

// question is a GET that may be sent together with others, as one request of the daily limit.
type question struct {
	address string
	body    json.RawMessage // the answer. nil: ask alone, which also tells what is wrong
}

func ask(how, soql string) *question {
	return &question{address: version + "/" + how + "?q=" + url.QueryEscape(soql)}
}

func (q *question) isQuery() bool { return strings.HasPrefix(q.address, version+"/query") }

// One composite request holds up to 25 questions, of which 5 may be queries, and counts as one:
// https://developer.salesforce.com/docs/atlas.en-us.api_rest.meta/api_rest/resources_composite_composite_post.htm
const (
	mostTogether = 25
	mostQueries  = 5
)

func packs(asks []*question) [][]*question {
	var queries, others []*question
	for _, q := range asks {
		if q.isQuery() {
			queries = append(queries, q)
		} else {
			others = append(others, q)
		}
	}
	var out [][]*question
	for len(queries)+len(others) > 0 {
		n := min(mostQueries, len(queries))
		pack := append([]*question(nil), queries[:n]...)
		queries = queries[n:]
		n = min(mostTogether-len(pack), len(others))
		pack, others = append(pack, others[:n]...), others[n:]
		out = append(out, pack)
	}
	return out
}

// together asks all questions with few requests. Whatever has no good answer stays without a
// body, and is asked again alone by the one who needs it.
func (g *source) together(ctx context.Context, asks []*question) error {
	var eg errgroup.Group
	eg.SetLimit(4)
	for _, pack := range packs(asks) {
		if len(pack) > 1 {
			eg.Go(appkit.Calm(func() error { g.pack(ctx, pack); return nil }))
		}
	}
	if err := eg.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

func (g *source) pack(ctx context.Context, asks []*question) {
	type part struct {
		Method string `json:"method"`
		URL    string `json:"url"`
		ID     string `json:"referenceId"`
	}
	in := struct {
		AllOrNone bool   `json:"allOrNone"`
		Parts     []part `json:"compositeRequest"`
	}{}
	byID := map[string]*question{}
	for i, q := range asks {
		id := fmt.Sprintf("q%d", i)
		byID[id] = q
		in.Parts = append(in.Parts, part{Method: http.MethodGet, URL: q.address, ID: id})
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return
	}
	res, body, err := g.c.Do(ctx, appkit.Req{Method: http.MethodPost, URL: g.base + version + "/composite", Body: raw, Tries: 2,
		Header: http.Header{"Accept": {"application/json"}, "Content-Type": {"application/json"}}})
	if res != nil {
		g.budget.heard(res.Header)
	}
	if err != nil {
		return
	}
	var out struct {
		Parts []struct {
			Body   json.RawMessage
			Status int    `json:"httpStatusCode"`
			ID     string `json:"referenceId"`
		} `json:"compositeResponse"`
	}
	if g.c.Decode(body, &out) != nil {
		return
	}
	for _, p := range out.Parts {
		if q := byID[p.ID]; q != nil && p.Status == http.StatusOK && len(p.Body) > 0 {
			q.body = p.Body
		}
	}
}

// answer decodes the answer to a question, and asks it now if there is none yet.
func (g *source) answer(ctx context.Context, q *question, out any) error {
	if q.body == nil {
		return g.fetchJSON(ctx, q.address, out)
	}
	return g.c.Decode(q.body, out)
}

// pages hands over the rows of a query page after page.
func (g *source) pages(ctx context.Context, q *question, take func([]record) error) error {
	for {
		var out struct {
			Done    *bool
			Next    string `json:"nextRecordsUrl"`
			Records []map[string]any
		}
		if err := g.answer(ctx, q, &out); err != nil {
			return err
		}
		if out.Done == nil || !*out.Done && !strings.HasPrefix(out.Next, "/services/data/") {
			return errors.New("Salesforce did not say where its answer goes on")
		}
		page := make([]record, len(out.Records))
		for i, r := range out.Records {
			page[i] = textOf(r)
		}
		if len(page) > 0 {
			if err := take(page); err != nil {
				return err
			}
		}
		if *out.Done {
			return nil
		}
		q = &question{address: out.Next}
	}
}

// query runs SOQL. how is "query", or "queryAll" to see deleted rows.
func (g *source) query(ctx context.Context, how, soql string, take func([]record) error) error {
	return g.pages(ctx, ask(how, soql), take)
}

// number is the answer to SELECT COUNT().
func (g *source) number(ctx context.Context, q *question) (int, error) {
	var out struct{ TotalSize *int }
	if err := g.answer(ctx, q, &out); err != nil {
		return 0, err
	}
	if out.TotalSize == nil {
		return 0, errors.New("Salesforce did not answer how many rows there are")
	}
	return *out.TotalSize, nil
}
