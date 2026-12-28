// Package proof compares a source table with its copy: in the lake, at another destination, or
// made by another tool from the same source (beside.go).
//
// Both sides are reduced to one checksum per row and added up per range of the row key. Only
// ranges that do not agree are read again, down to the keys that differ. The source keeps
// changing meanwhile, so a difference counts only when it is still there after the lake has
// everything the source had, for a row that did not change in between (confirm.go).
//
// Results hold counts and column names, and keys only as keyed hashes.
package proof

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
)

const (
	pageRows     = 2000
	minPageRows  = 50
	maxSuspects  = 20_000  // keys looked at one by one
	maxNarrowed  = 500_000 // rows kept in memory while looking for the keys that differ
	maxListed    = 100     // differing keys in the result
	defaultLimit = 2 * time.Hour
)

// Register adds this package's job handlers.
func Register(w *worker.Worker) {
	limit := defaultLimit
	if v := os.Getenv("PROOF_TIME_LIMIT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			limit = d
		} else {
			slog.Error("PROOF_TIME_LIMIT is not a duration such as 2h, using the default", "default", defaultLimit)
		}
	}
	l := lake.New(w.CP)
	w.Handle(contract.JobProof, func(ctx context.Context, job *contract.Job) (any, error) {
		return run(ctx, w.CP, l, job, limit)
	})
	go rounds(context.Background(), w.CP)
}

// rounds makes the control plane start what is due by schedule, and look at what has finished.
func rounds(ctx context.Context, c *cp.Client) {
	for failed := false; ; time.Sleep(roundEvery) {
		_, err := c.Do(ctx, http.MethodPost, "/proofs/round", nil, nil, nil)
		if err != nil && !failed {
			slog.Error("scheduled comparisons are not started", "err", err)
		}
		failed = err != nil
	}
}

const roundEvery = 20 * time.Second

// result is stored with the job and in the ledger. The control plane reads these names in
// services/platform/privacy_proof.py.
type result struct {
	SourceRows      int64          `json:"source_rows"`
	LakeRows        int64          `json:"lake_rows"`
	Missing         int            `json:"missing"`
	Extra           int            `json:"extra"`
	Different       int            `json:"different"`
	Duplicates      int            `json:"duplicates"`
	Unconfirmed     int            `json:"unconfirmed"`
	Suppressed      int64          `json:"suppressed_rows"`
	Epoch           uint64         `json:"epoch"`
	SafePos         *contract.Pos  `json:"safe_pos"`
	Snapshot        string         `json:"snapshot_id"`
	Segments        int            `json:"segments"`
	SegmentsUnequal int            `json:"segments_unequal"`
	Compared        []string       `json:"columns_compared"`
	Skipped         []skipped      `json:"columns_skipped"`
	Truncated       bool           `json:"truncated"`
	Differing       []differingKey `json:"differing_keys"`
	Notes           []string       `json:"notes"`

	Copy      string         `json:"copy"`       // kind of the destination
	NotJudged int64          `json:"not_judged"` // rows only in the copy that the source may have forgotten
	Misfits   int64          `json:"misfit_rows"`
	Since     *time.Time     `json:"since"` // only rows with a time from then on were compared
	ByColumn  map[string]int `json:"columns_different"`
	Rounded   []skipped      `json:"columns_rounded"` // compared, but the copy's type keeps less
	Versions  bool           `json:"versions_compared"`
	Unseen    int            `json:"fields_not_in_copy"` // of MongoDB documents
	Types     []types        `json:"column_types,omitempty"`
	Beside    *beside        `json:"beside,omitempty"`
	Repair    *repaired      `json:"repair,omitempty"`
}

// types is a column on both sides, for the report beside another tool.
type types struct {
	Column string `json:"column"`
	Source string `json:"source"`
	Copy   string `json:"copy"`
}

type differingKey struct {
	Kind string `json:"kind"`
	Hash string `json:"key_hash"` // HMAC of the key with PERSON_HASH_KEY
}

func (r *result) note(format string, args ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, args...))
}

// comparison is one table with one copy.
type comparison struct {
	cp     *cp.Client
	job    *contract.Job
	src    source
	copy   copySide
	at     *place // nil: the lake table of the job
	plan   *plan
	stopAt time.Time
	out    *result
	old    int64             // source rows beyond the retention limit
	forget string            // why the source may have forgotten rows that the copy has
	kept   map[string]string // the differences by key, when somebody needs them afterwards
}

func run(ctx context.Context, client *cp.Client, l *lake.Lake, job *contract.Job, limit time.Duration) (any, error) {
	stopAt := time.Now().Add(limit)
	var t task
	code, err := client.Do(ctx, http.MethodGet, jobPath(job, "proof"), nil, nil, &t)
	if err != nil {
		err = refusal(err)
		switch code {
		case http.StatusUnprocessableEntity, http.StatusConflict, http.StatusForbidden:
			err = worker.Permanent(err)
		}
		return nil, err
	}
	t.sourceNames()
	who, err := newPeople(&t)
	if err != nil {
		return nil, err
	}
	c, err := openComparison(ctx, client, l, job, &t, who, t.Copy, stopAt)
	if err != nil {
		return nil, err
	}
	defer c.close()
	if t.Other != nil || t.Repair {
		c.kept = map[string]string{}
	}
	if err := c.compare(ctx); err != nil {
		return nil, err
	}
	switch {
	case t.Other != nil:
		err = c.beside(ctx, l, &t, who)
	case t.Repair:
		err = c.repair(ctx, &t)
	}
	return c.out, err
}

// openComparison opens both sides and matches their columns.
func openComparison(ctx context.Context, client *cp.Client, l *lake.Lake, job *contract.Job, t *task, who *people, at *place, stopAt time.Time) (_ *comparison, err error) {
	c := &comparison{cp: client, job: job, at: at, stopAt: stopAt, out: &result{Skipped: []skipped{}, Differing: []differingKey{}, Notes: []string{},
		ByColumn: map[string]int{}, Rounded: []skipped{}, Copy: kindLake}}
	if at != nil {
		c.out.Copy = at.Kind
	}
	if c.copy, err = openCopy(ctx, l, job, at); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			c.close()
		}
	}()
	fields, err := c.copy.fields()
	if err != nil {
		return nil, err
	}
	mine := *t
	mine.view = view{named: c.copy.named, label: c.copy.label()}
	if at != nil {
		mine.view.deleted = at.DeletedColumn
	}
	mine.view.docs, _ = c.copy.(*docsCopy)
	if c.src, c.plan, err = openSource(ctx, &mine, fields, who); err != nil {
		return nil, err
	}
	if err = c.plan.limit(t.Retention); err != nil {
		return nil, err
	}
	if err = c.plan.only(t.Recent); err != nil {
		return nil, err
	}
	if s, ok := c.src.(*connectSource); ok {
		s.stopAt, c.forget = stopAt, s.traits.Forgets
	}
	if c.plan.doc != nil {
		inner := c.src
		c.src = &docSource{source: inner, pages: func(ctx context.Context, each func([]record) error) error {
			return eachPage(ctx, inner, stopAt, nil, nil, each)
		}}
	}
	c.out.Compared, c.out.Skipped = c.plan.names(), append(c.out.Skipped, c.plan.skipped...)
	c.out.Versions = c.plan.doc != nil && c.plan.doc.versions
	for i := range c.plan.columns {
		col := &c.plan.columns[i]
		if why := col.rounded(); why != "" {
			c.out.Rounded = append(c.out.Rounded, skipped{col.lake, why})
		}
		if col.src.typeName != "" {
			c.out.Types = append(c.out.Types, types{col.lake, col.src.typeName, col.typeName})
		}
	}
	if s := c.copy.note(); s != "" {
		c.out.note("%s", s)
	}
	if t.Recent != nil {
		since := time.UnixMicro(c.plan.since).UTC()
		c.out.Since = &since
		c.out.note("Only rows whose %s is from the last %d hours were compared. A row that was deleted at the source and is older in the copy is found only by a comparison of the whole table.", t.Recent.Column, t.Recent.Hours)
	}
	return c, nil
}

func (c *comparison) close() {
	if c.src != nil {
		c.src.close()
	}
	if c.copy != nil {
		c.copy.close()
	}
}

// refusal is what the control plane says to people. Anything else in its answer could repeat what
// was sent to it, so it is left out.
func refusal(err error) error {
	_, body, ok := strings.Cut(err.Error(), ": {")
	if !ok {
		return err
	}
	var out struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal([]byte("{"+body), &out) != nil || out.Detail == "" {
		return errors.New("the control plane refused the request")
	}
	return errors.New(out.Detail)
}

func jobPath(job *contract.Job, what string) string {
	return fmt.Sprintf("/privacy/jobs/%s/%s?attempt=%d", job.ID, what, job.Attempt)
}

func (c *comparison) compare(ctx context.Context) error {
	seg, err := c.readSource(ctx)
	if err != nil {
		return err
	}
	// The copy is read after the source, so that it had time to receive what we saw there.
	if err := c.copy.refresh(ctx); err != nil {
		return err
	}
	c.out.Snapshot = c.copy.version()
	var in span
	if seg.cut {
		in.to = &seg.ends[len(seg.ends)-1]
	}
	err = c.copy.scan(ctx, c.plan, in, func(r record) error {
		if i := seg.find(r.key); i >= 0 {
			seg.dst[i].add(r.sum)
			c.out.LakeRows++
		}
		return nil
	})
	if err != nil {
		return err
	}
	c.out.Misfits = c.plan.misfitRows
	if n := c.out.Misfits; n > 0 {
		c.out.note("%d rows of %s have values that did not fit their column. The column is empty there, and the original in _cdc_misfits was compared.", n, c.copy.label())
	}
	if d := c.plan.doc; d != nil && !d.versions {
		c.out.note("Only the number of documents and their keys were compared, because the columns with the text are not plain text at the source or are changed by a step.")
	}
	if n := len(c.plan.unseen); n > 0 && c.plan.doc == nil {
		c.out.Unseen = n // names are left out: a document's field names can be data
		c.out.note("%d fields of source documents have no column in %s and were not compared.", n, c.copy.label())
	}
	if c.plan.aged >= 0 {
		c.out.note("%d source rows from before %s were left out, because this table's limit deletes such rows from the lake.",
			c.old, time.UnixMicro(c.plan.before).UTC().Format(time.DateOnly))
	}
	unequal := seg.differing()
	c.out.Segments, c.out.SegmentsUnequal = seg.used(), len(unequal)
	if len(unequal) > 0 {
		suspects, err := c.narrow(ctx, seg, unequal)
		if err != nil {
			return err
		}
		if err := c.confirm(ctx, suspects); err != nil {
			return err
		}
	}
	if c.out.SafePos == nil {
		if at, _, err := c.copyPosition(ctx); err == nil && at.Pos != (contract.Pos{}) {
			c.out.Epoch, c.out.SafePos = at.Epoch, &at.Pos
		}
	}
	return nil
}

var errOrder = errors.New("the source sorts keys in another order")

// readSource reads the whole table in small steps and adds up its segments.
func (c *comparison) readSource(ctx context.Context) (*segments, error) {
	forms := c.plan.keyForms()
	if c.src.ranged() {
		seg := &segments{forms: forms}
		err := c.eachPage(ctx, nil, nil, func(page []record) error {
			last := ""
			if len(seg.ends) > 0 {
				last = seg.ends[len(seg.ends)-1]
			}
			var t tally
			for i, r := range page {
				if (i > 0 || len(seg.ends) > 0) && compareKeys(last, r.key, forms) >= 0 {
					return errOrder
				}
				last = r.key
				c.count(r, &t)
			}
			seg.ends, seg.src = append(seg.ends, last), append(seg.src, t)
			return nil
		})
		switch {
		case err == nil, errors.Is(err, errTime) && len(seg.ends) > 0:
			if err != nil {
				seg.cut = true
				c.out.Truncated = true
				c.out.note("The time limit was reached, so only the first part of the table was compared, in key order.")
			}
			if len(seg.ends) == 0 { // an empty source: everything in the lake is extra
				seg.ends, seg.src = []string{""}, []tally{{}}
			}
			seg.dst = make([]tally, len(seg.src))
			return seg, nil
		case !errors.Is(err, errOrder):
			return nil, err
		}
		c.out.SourceRows, c.out.Suppressed, c.old = 0, 0, 0
		c.out.note("The source sorts keys by its own language rules, so rows were grouped by a hash of the key instead of by key ranges.")
	}
	seg := newHashSegments(forms)
	err := c.eachPage(ctx, nil, nil, func(page []record) error {
		for _, r := range page {
			c.count(r, &seg.src[seg.find(r.key)])
		}
		return nil
	})
	return seg, err
}

// count adds a source row. Rows of erased people are left out: finding them in the lake is a difference.
func (c *comparison) count(r record, t *tally) {
	if r.outside {
		return
	}
	if r.old {
		c.old++
		return
	}
	if r.suppressed {
		c.out.Suppressed++
		return
	}
	c.out.SourceRows++
	t.add(r.sum)
}

var errTime = worker.Permanent(errors.New("the table could not be read within the time limit (PROOF_TIME_LIMIT)"))

// eachPage reads the rows with after < key <= to, resting as long as the source worked.
func (c *comparison) eachPage(ctx context.Context, after, to *string, each func([]record) error) error {
	return eachPage(ctx, c.src, c.stopAt, after, to, each)
}

func eachPage(ctx context.Context, src source, stopAt time.Time, after, to *string, each func([]record) error) error {
	if w, ok := src.(wholeSource); ok {
		return w.all(ctx, each)
	}
	limit := pageRows
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(stopAt) {
			return errTime
		}
		start := time.Now()
		page, err := src.page(ctx, after, to, limit)
		if errors.Is(err, errSlow) && limit > minPageRows {
			limit = max(limit/4, minPageRows)
			rest(ctx, 5*time.Second)
			continue
		}
		if err != nil {
			return fmt.Errorf("read the source table: %w", err)
		}
		if len(page) == 0 {
			return nil
		}
		if err := each(page); err != nil {
			return err
		}
		if len(page) < limit {
			return nil
		}
		last := page[len(page)-1].key
		after = &last
		rest(ctx, min(max(time.Since(start), 10*time.Millisecond), 5*time.Second))
	}
}

func hashKey(key string) string {
	secret, err := erase.HashKey()
	if err != nil {
		return ""
	}
	return erase.Hash(secret, key)
}
