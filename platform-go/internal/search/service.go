package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/personal"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// Service answers questions of callers whose token was checked.
type Service struct {
	Engine  *policy.Engine
	Catalog *Catalog
	Journal *Journal

	limits limiter
	busy   chan struct{}
}

const (
	mostAtOnce   = 32 // questions that are worked on at the same time
	mostQuestion = 4000
	mostHits     = 50
	usualHits    = 10
	patience     = 20 * time.Second
)

func New(e *policy.Engine, c *Catalog, j *Journal) *Service {
	return &Service{Engine: e, Catalog: c, Journal: j, busy: make(chan struct{}, mostAtOnce)}
}

// Question is what a caller sends. There is no way to say who is asking: that comes from the token.
type Question struct {
	Collection string         `json:"collection" jsonschema:"name of the collection to search, from list_collections"`
	Question   string         `json:"question" jsonschema:"what to look for, in plain words"`
	Limit      int            `json:"limit,omitempty" jsonschema:"how many pieces of text to return, 1 to 50, usually 10"`
	Filter     map[string]any `json:"filter,omitempty" jsonschema:"only documents whose columns have exactly these values"`
	Meaning    bool           `json:"meaning_only,omitempty" jsonschema:"do not look for the exact words"`
}

type Hit struct {
	Document string         `json:"document"`
	Piece    int            `json:"piece"`
	Text     string         `json:"text"`
	Columns  map[string]any `json:"columns"`
	Score    float64        `json:"score"`
}

type Answer struct {
	Collection string `json:"collection"`
	Hits       []Hit  `json:"hits"`
	Words      bool   `json:"words_searched"`
	Note       string `json:"note,omitempty"`
}

// Fault is an error whose text the caller may read.
type Fault struct {
	Status int
	Text   string
}

func (f *Fault) Error() string { return f.Text }

func fault(status int, text string, args ...any) *Fault {
	return &Fault{status, fmt.Sprintf(text, args...)}
}

var modules = []string{contract.ModuleAccess, contract.ModuleResidency}

// caller is who asks, worked out from the claims.
type caller struct {
	callers    []access.Caller
	principals []vectors.Principal
}

func (s *Service) caller(claims map[string]any) (*caller, error) {
	state := s.Engine.State()
	if state == nil {
		return nil, fault(http.StatusServiceUnavailable, "the access rules are not available, so nothing can be shown")
	}
	said := access.ClaimsFrom(claims)
	c := &caller{callers: access.Callers(state, said)}
	list, ok := access.PrincipalsOf(state, said, c.callers)
	if !ok || len(list) == 0 {
		return nil, fault(http.StatusForbidden, "the token is valid, but the person or the application in it is not known here. Applications must be registered as agents")
	}
	for _, p := range list {
		c.principals = append(c.principals, vectors.Principal{Email: p.Email, Own: p.Own})
	}
	return c, nil
}

func (c *caller) who() (who, behind string) {
	var names []string
	for _, x := range c.callers {
		names, behind = append(names, x.Who), x.OnBehalfOf
	}
	return strings.Join(names, " > "), behind
}

// Ask answers one question.
func (s *Service) Ask(ctx context.Context, claims map[string]any, q Question) (*Answer, error) {
	start := time.Now()
	c, err := s.caller(claims)
	if err != nil {
		return nil, err
	}
	list, ok := s.Catalog.List()
	if !ok {
		return nil, fault(http.StatusServiceUnavailable, "the list of collections is not available, so nothing can be shown")
	}
	x := list[q.Collection]
	if x == nil {
		return nil, fault(http.StatusNotFound, "there is no collection with this name")
	}
	if s.Journal.Full() {
		return nil, fault(http.StatusServiceUnavailable, "the log of questions cannot be written, so no questions are answered")
	}
	e := Entry{ID: uuid.NewString(), Collection: x.ID, At: start.UTC(), Outcome: "answered"}
	e.Who, e.OnBehalfOf = c.who()
	if x.LogQuestions {
		e.Question = q.Question[:min(len(q.Question), mostQuestion)]
		e.Question = strings.ToValidUTF8(e.Question, "")
	}
	out, err := s.answer(ctx, c, x, q, &e)
	var f *Fault
	switch {
	case errors.As(err, &f) && f.Status < 500:
		e.Outcome = "refused"
	case err != nil:
		e.Outcome = "failed"
	}
	e.Millis = time.Since(start).Milliseconds()
	s.Journal.Add(e)
	return out, err
}

func (s *Service) answer(ctx context.Context, c *caller, x *Collection, q Question, e *Entry) (*Answer, error) {
	if !s.limits.allow(e.Who+"\x00"+e.OnBehalfOf+"\x00"+x.ID, x.PerMinute) {
		return nil, fault(http.StatusTooManyRequests, "too many questions. This collection allows %d per minute", x.PerMinute)
	}
	if strings.TrimSpace(q.Question) == "" {
		return nil, fault(http.StatusBadRequest, "the question is empty")
	}
	if len(q.Question) > mostQuestion {
		return nil, fault(http.StatusBadRequest, "the question is longer than %d bytes", mostQuestion)
	}
	if q.Limit == 0 {
		q.Limit = usualHits
	}
	if q.Limit < 0 || q.Limit > mostHits {
		return nil, fault(http.StatusBadRequest, "limit must be between 1 and %d", mostHits)
	}
	select {
	case s.busy <- struct{}{}:
		defer func() { <-s.busy }()
	default:
		return nil, fault(http.StatusServiceUnavailable, "too many questions are being answered at the moment. Try again soon")
	}
	ctx, stop := context.WithTimeout(ctx, patience)
	defer stop()
	r, done, err := s.Catalog.Reader(ctx, x, false)
	if err != nil {
		return nil, s.explain(x, err)
	}
	defer done()

	rules, err := s.rules(c, x, r)
	if err != nil {
		return nil, err
	}
	ask := vectors.Ask{Question: q.Question, Principals: c.principals, Limit: q.Limit, Meaning: q.Meaning}
	for name, value := range q.Filter {
		if rules.masks[strings.ToLower(name)] != "" { // the answer would tell what the mask hides
			return nil, fault(http.StatusForbidden, "a rule hides the column %s from you, so you cannot filter by it", name)
		}
		where, err := r.Condition(name, value)
		if err != nil {
			return nil, fault(http.StatusBadRequest, "%s", err)
		}
		ask.Where = append(ask.Where, where)
	}
	found, err := r.Search(ctx, ask)
	if err != nil {
		return nil, s.explain(x, err)
	}
	out := &Answer{Collection: x.Name, Hits: make([]Hit, len(found.Hits)), Words: found.Words, Note: found.Note}
	for i, h := range found.Hits {
		out.Hits[i] = rules.show(r, h)
	}
	e.Hits, e.Held, e.Hidden, e.Words = len(out.Hits), found.Held, rules.hidden, found.Words
	return out, nil
}

// explain keeps the reason in our log. The caller learns only what can be said to everybody.
func (s *Service) explain(x *Collection, err error) error {
	slog.Error("a collection could not be searched", "collection", x.Name, "err", err)
	if errors.Is(err, vectors.ErrNotReady) {
		return fault(http.StatusServiceUnavailable, "this collection is not ready to be searched yet")
	}
	return fault(http.StatusServiceUnavailable, "the collection could not be searched just now, so nothing is shown")
}

// rules is what the access rules say about one caller and one collection.
type rules struct {
	masks  map[string]string // column in lower case -> how to hide it
	clean  *access.TextCleaner
	hidden int
}

func about(x *Collection, r *vectors.Reader) (q contract.Question, text []string) {
	q = contract.Question{Action: "tool", Engine: "search", Tool: "search/" + x.Name,
		Tables: []contract.Table{{Ref: strings.ToLower(x.Schema + "." + x.Table)}}}
	note, known := r.About()
	if known { // otherwise the columns stay unknown, which rules treat as "all"
		columns := slices.Clone(note.Text)
		for _, c := range note.Columns {
			columns = append(columns, c.Name)
		}
		q.Tables[0].Columns = columns
	}
	return q, note.Text
}

func (s *Service) rules(c *caller, x *Collection, r *vectors.Reader) (*rules, error) {
	q, text := about(x, r)
	a := access.DecideAll(s.Engine.Decide, q, c.callers, modules...)
	no := func(why string) error {
		return fault(http.StatusForbidden, "a rule does not allow this search: %s", why)
	}
	out := &rules{masks: map[string]string{}, clean: access.NewTextCleaner(s.Engine.Decide, q, c.callers)}
	switch {
	case a.Decision == contract.Deny.String():
		return nil, no(a.Reason)
	case len(a.Filters) > 0 || a.Decision == contract.Filter.String():
		return nil, no("it shows only some rows of this table, and a search cannot apply that")
	case a.Decision != contract.Allow.String() && a.Decision != contract.Mask.String():
		return nil, no("its answer was not understood")
	}
	for _, m := range a.Masks {
		// The order of the hits would still tell what is in a hidden text.
		if slices.ContainsFunc(text, func(t string) bool { return strings.EqualFold(t, m.Column) }) {
			return nil, no("it hides the column " + m.Column + ", which is the text that is searched")
		}
		if !slices.ContainsFunc(q.Tables[0].Columns, func(n string) bool { return strings.EqualFold(n, m.Column) }) {
			return nil, no("it hides a column that is not known here")
		}
		out.masks[strings.ToLower(m.Column)] = m.Type
	}
	return out, nil
}

// show turns a piece into what the caller may see of it.
func (r *rules) show(from *vectors.Reader, h vectors.Hit) Hit {
	out := Hit{Document: from.Key(h), Piece: h.No, Text: r.text(h.Text), Columns: map[string]any{}, Score: h.Score}
	note, _ := from.About()
	if out.Document == "" || slices.ContainsFunc(note.Keys, func(k string) bool { return r.masks[strings.ToLower(k)] != "" }) {
		out.Document = h.Doc // a hash of the key
	} else {
		out.Document = r.text(out.Document)
	}
	for name, v := range h.Columns {
		if mask := r.masks[strings.ToLower(name)]; mask != "" {
			s, isText := v.(string)
			if !isText {
				s = "" // part of a number or a list would show too much
			}
			out.Columns[name], r.hidden = personal.Hide(mask, s), r.hidden+1
			continue
		}
		out.Columns[name] = r.value(v)
	}
	return out
}

func (r *rules) text(s string) string {
	s, taken := r.clean.Clean(s)
	for _, n := range taken {
		r.hidden += n
	}
	return s
}

func (r *rules) value(v any) any {
	switch x := v.(type) {
	case string:
		return r.text(x)
	case []any:
		out := make([]any, len(x))
		for i, y := range x {
			out[i] = r.value(y)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, y := range x {
			out[r.text(k)] = r.value(y)
		}
		return out
	case nil, bool:
		return v
	}
	raw, err := json.Marshal(v) // a number can be a telephone number
	if err != nil || r.text(string(raw)) != string(raw) {
		return nil
	}
	return v
}

// Listed is a collection that the caller may search.
type Listed struct {
	Name   string   `json:"name"`
	About  string   `json:"description,omitempty"`
	Filter []string `json:"filter_columns,omitempty"`
}

// List names the collections that the rules allow. That somebody may search one does not say
// that there is a document for them in it.
func (s *Service) List(claims map[string]any) ([]Listed, error) {
	c, err := s.caller(claims)
	if err != nil {
		return nil, err
	}
	all, ok := s.Catalog.List()
	if !ok {
		return nil, fault(http.StatusServiceUnavailable, "the list of collections is not available")
	}
	out := []Listed{}
	for _, x := range all {
		q := contract.Question{Action: "tool", Engine: "search", Tool: "search/" + x.Name,
			Tables: []contract.Table{{Ref: strings.ToLower(x.Schema + "." + x.Table), Columns: []string{}}}}
		if a := access.DecideAll(s.Engine.Check, q, c.callers, modules...); a.Decision != contract.Deny.String() && len(a.Filters) == 0 {
			var filter []string
			for _, f := range strings.FieldsFunc(x.Settings.Str("filter_columns"), func(r rune) bool { return r == ',' || r == '\n' }) {
				if f = strings.TrimSpace(f); f != "" {
					filter = append(filter, f)
				}
			}
			out = append(out, Listed{Name: x.Name, About: x.About, Filter: filter})
		}
	}
	slices.SortFunc(out, func(a, b Listed) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
