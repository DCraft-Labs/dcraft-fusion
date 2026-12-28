package connect

// The data contracts of one connection: loaded from the control plane, used by the writer, and reported back. Like
// contracts_rules.go, this file is the same in cdc-sink-go and platform-go/internal/connect.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	contractsEvery = 30 * time.Second
	contractsWait  = 5 * time.Second // between two looks while a table waits for a person
	schemaRule     = "schema"
	aloneRows      = 4096 // so many rows are checked by one goroutine
)

// contractTable is the contract of one table. It is not changed after it was loaded.
type contractTable struct {
	ID      string          `json:"contract_id"`
	Number  int             `json:"number"`
	Rules   []ruleSpec      `json:"rules"`
	Schemas map[string]bool `json:"schemas"` // by schema_id: the columns are as agreed. nil: they only warn
	rules   *rowRules
}

type contractList struct {
	conn string
	call func(ctx context.Context, method, path string, in, out any) error
	wait time.Duration

	mu      sync.Mutex
	loaded  bool
	digest  string
	tables  map[string]*contractTable // by "schema.table" in lower case
	counts  map[contractCount]*ruleCounts
	waiting []heldRule
}

type contractCount struct {
	id     string
	number int
}

type ruleCounts struct {
	rows   int64
	broken map[string]int64
}

// heldRule is a rule that says to hold the table, and how many rows of this batch break it.
type heldRule struct {
	Contract string `json:"contract_id"`
	Rule     string `json:"rule_id"`
	Rows     int64  `json:"rows"`
}

func newContractList(conn string, call func(ctx context.Context, method, path string, in, out any) error) *contractList {
	return &contractList{conn: conn, call: call, wait: contractsWait, counts: map[contractCount]*ruleCounts{}}
}

func (c *contractList) load(ctx context.Context) error {
	var in struct {
		Digest string                    `json:"digest"`
		Tables map[string]*contractTable `json:"tables"`
	}
	if err := c.call(ctx, http.MethodGet, "/contracts/"+c.conn, nil, &in); err != nil {
		return fmt.Errorf("the data contracts cannot be loaded: %w", err)
	}
	for _, t := range in.Tables {
		t.rules = newRowRules(t.Rules)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.digest, c.tables, c.loaded = in.Digest, in.Tables, true
	return nil
}

// first loads the list unless there is one. Nothing may be written before.
func (c *contractList) first(ctx context.Context) error {
	c.mu.Lock()
	loaded := c.loaded
	c.mu.Unlock()
	if loaded {
		return nil
	}
	return c.load(ctx)
}

// follow keeps the list up to date and reports, until ctx ends. When nobody answers, the last list stays.
func (c *contractList) follow(ctx context.Context) {
	for t := time.NewTicker(contractsEvery); ; {
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
			if err := errors.Join(c.load(ctx), c.report(ctx)); err != nil && ctx.Err() == nil {
				slog.Warn("data contracts", "connection", c.conn, "err", err)
			}
		}
	}
}

func (c *contractList) table(name string) *contractTable {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tables[strings.ToLower(name)]
}

// agreed tells whether the contract allows these columns.
func (c *contractList) agreed(ctx context.Context, name string, schema int64) (bool, error) {
	id := strconv.FormatInt(schema, 10)
	t := c.table(name)
	if t == nil || t.Schemas == nil || schema == 0 {
		return true, nil
	}
	if ok, known := t.Schemas[id]; known {
		return ok, nil
	}
	if err := c.load(ctx); err != nil { // the columns are newer than the list
		return false, err
	}
	if t = c.table(name); t == nil || t.Schemas == nil {
		return true, nil
	}
	ok, known := t.Schemas[id]
	if !known {
		return false, fmt.Errorf("the control plane does not know the columns %s of %s, so its data contract cannot be checked", id, name)
	}
	return ok, nil
}

// judged is what one table has in one batch.
type judged struct {
	table  *contractTable
	rows   int64
	broken []int64 // by rule
	aside  []brokenRow
}

type brokenRow struct {
	at   int
	rule int32
}

// judge checks n rows; doc gives the text of one, "" for a deletion.
func (t *contractTable) judge(n int, doc func(i int) string) judged {
	out := judged{table: t, broken: make([]int64, len(t.Rules))}
	if len(t.Rules) == 0 {
		return out
	}
	parts := min(4, runtime.GOMAXPROCS(0), n/aloneRows+1)
	found := make([]judged, parts)
	one := func(p int) {
		f := judged{broken: make([]int64, len(t.Rules))}
		c := t.rules.checker()
		for i := n * p / parts; i < n*(p+1)/parts; i++ {
			text := doc(i)
			if text == "" {
				continue
			}
			f.rows++
			aside := int32(-1)
			for _, r := range c.broken(text) {
				if f.broken[r]++; t.Rules[r].Action == "aside" && aside < 0 {
					aside = r
				}
			}
			if aside >= 0 {
				f.aside = append(f.aside, brokenRow{i, aside})
			}
		}
		found[p] = f
	}
	var others sync.WaitGroup
	for p := 1; p < parts; p++ {
		others.Go(func() { one(p) })
	}
	one(0)
	others.Wait()
	for _, f := range found {
		out.rows += f.rows
		out.aside = append(out.aside, f.aside...)
		for r, k := range f.broken {
			out.broken[r] += k
		}
	}
	return out
}

func (j *judged) held() (out []heldRule) {
	for r, n := range j.broken {
		if n > 0 && j.table.Rules[r].Action == "hold" {
			out = append(out, heldRule{j.table.ID, j.table.Rules[r].ID, n})
		}
	}
	return out
}

// why is the text kept with a row that is set aside. It never holds the value.
func (t *contractTable) why(rule int32) string {
	if r := t.Rules[rule]; r.Check == "required" {
		return "its data contract does not allow it: " + r.Column + " is empty"
	}
	return "its data contract does not allow it: " + t.Rules[rule].Column + " has a value that is not allowed"
}

// count adds what was found in a batch.
func (c *contractList) count(all []judged) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, j := range all {
		k := contractCount{j.table.ID, j.table.Number}
		n := c.counts[k]
		if n == nil {
			n = &ruleCounts{broken: map[string]int64{}}
			c.counts[k] = n
		}
		n.rows += j.rows
		for r, b := range j.broken {
			if b > 0 {
				n.broken[j.table.Rules[r].ID] += b
			}
		}
	}
}

// hold tells what the connection waits for, waits a little and loads the contracts again.
func (c *contractList) hold(ctx context.Context, now []heldRule) {
	c.mu.Lock()
	changed := !slices.Equal(c.waiting, now)
	c.waiting = now
	c.mu.Unlock()
	if changed {
		slog.Warn("writing waits for a decision about a data contract", "connection", c.conn, "rules", len(now))
		if err := c.report(ctx); err != nil {
			slog.Warn("data contracts", "connection", c.conn, "err", err)
			c.mu.Lock()
			c.waiting = nil // tell it again next time
			c.mu.Unlock()
		}
	}
	select {
	case <-ctx.Done():
	case <-time.After(c.wait):
	}
	if err := c.load(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("data contracts", "connection", c.conn, "err", err)
	}
}

func (c *contractList) goOn(ctx context.Context) {
	c.mu.Lock()
	waited := len(c.waiting) > 0
	c.waiting = nil
	c.mu.Unlock()
	if waited {
		_ = c.report(ctx) // follow says it again
	}
}

// report sends names of rules and numbers of rows. What could not be sent is sent next time.
func (c *contractList) report(ctx context.Context) error {
	type checked struct {
		ID     string           `json:"contract_id"`
		Number int              `json:"number"`
		Rows   int64            `json:"rows"`
		Broken map[string]int64 `json:"broken"`
	}
	c.mu.Lock()
	if len(c.tables) == 0 && len(c.counts) == 0 {
		c.mu.Unlock()
		return nil
	}
	sent, body := c.counts, struct {
		Digest  string     `json:"digest"`
		Checked []checked  `json:"checked"`
		Waiting []heldRule `json:"waiting"`
	}{c.digest, []checked{}, append([]heldRule{}, c.waiting...)}
	c.counts = map[contractCount]*ruleCounts{}
	c.mu.Unlock()
	for k, n := range sent {
		body.Checked = append(body.Checked, checked{k.id, k.number, n.rows, n.broken})
	}
	err := c.call(ctx, http.MethodPost, "/contracts/"+c.conn+"/report", body, nil)
	if err == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, old := range sent {
		n := c.counts[k]
		if n == nil {
			c.counts[k] = old
			continue
		}
		n.rows += old.rows
		for r, b := range old.broken {
			n.broken[r] += b
		}
	}
	return err
}
