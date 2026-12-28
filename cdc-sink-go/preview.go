package main

// Shows what the transform steps of a lake destination do with a few rows. Nothing is written, and no catalog or storage
// is asked. The control plane puts a question into a Redis list and waits for the answer in a key of its own. The rows
// take the way of real ones: inputSchema, BuildRecords and Transformer.Run.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/redis/go-redis/v9"
)

const (
	previewQuestions = "fusion:preview:iceberg"
	previewAnswer    = "fusion:preview:answer:"
	previewRows      = 100
	previewTime      = 20 * time.Second
	previewKept      = time.Minute
)

type previewQuestion struct {
	ID      string            `json:"id"`
	Until   float64           `json:"until"` // seconds since 1970; nobody waits any more afterwards
	Columns []SourceColumn    `json:"columns"`
	Keys    []string          `json:"keys"`
	Steps   json.RawMessage   `json:"steps"`
	Rows    []json.RawMessage `json:"rows"`
}

type previewColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type previewRow struct {
	Before  json.RawMessage `json:"before,omitempty"`
	After   json.RawMessage `json:"after,omitempty"` // missing when the row would be set aside
	Error   string          `json:"error,omitempty"`
	Misfits []string        `json:"misfits,omitempty"`
}

type previewReply struct {
	Refused   string          `json:"refused,omitempty"`
	Error     string          `json:"error,omitempty"`
	ColumnsIn []previewColumn `json:"columns_in"`
	Columns   []previewColumn `json:"columns"`
	Rows      []previewRow    `json:"rows"`
	Children  map[string]int  `json:"children,omitempty"` // rows for child tables, by table
}

func servePreviews(ctx context.Context, rdb *redis.Client) {
	for ctx.Err() == nil {
		found, err := rdb.BLPop(ctx, 5*time.Second, previewQuestions).Result()
		if err != nil {
			if !errors.Is(err, redis.Nil) {
				log.Printf("wait for previews: %v", err)
				time.Sleep(2 * time.Second)
			}
			continue
		}
		var q previewQuestion
		if err := json.Unmarshal([]byte(found[1]), &q); err != nil || q.ID == "" {
			log.Print("a question for a preview cannot be read")
			continue
		}
		if q.Until < float64(time.Now().Unix()) {
			continue
		}
		answer, err := json.Marshal(safePreview(ctx, q))
		if err != nil {
			log.Print("a preview cannot be written as JSON")
			answer = []byte(`{"error":"The rows cannot be shown."}`)
		}
		pipe := rdb.TxPipeline()
		pipe.RPush(ctx, previewAnswer+q.ID, answer)
		pipe.Expire(ctx, previewAnswer+q.ID, previewKept)
		if _, err := pipe.Exec(ctx); err != nil {
			log.Printf("answer a preview: %v", err)
		}
	}
}

// safePreview keeps the writer alive whatever a person types into a step.
func safePreview(ctx context.Context, q previewQuestion) (out *previewReply) {
	defer func() {
		if recover() != nil {
			log.Print("a preview panicked")
			out = &previewReply{Error: "The lake writer could not run the steps on these rows."}
		}
	}()
	ctx, stop := context.WithTimeout(ctx, previewTime)
	defer stop()
	var err error
	if out, err = runPreview(ctx, q); err != nil {
		if ctx.Err() != nil {
			return &previewReply{Refused: fmt.Sprintf("the steps did not finish within %.0f seconds", previewTime.Seconds())}
		}
		return &previewReply{Refused: previewWords(err)}
	}
	return out
}

// previewTransformer is a small engine beside those of the writer.
func previewTransformer() (*Transformer, error) { return newTransformer(1, "256MB") }

func runPreview(ctx context.Context, q previewQuestion) (*previewReply, error) {
	steps, err := ParseSteps(string(q.Steps))
	if err != nil {
		return nil, err
	}
	if len(q.Rows) > previewRows {
		q.Rows = q.Rows[:previewRows]
	}
	if len(q.Rows) == 0 || len(q.Keys) == 0 {
		return nil, errors.New("there are no rows or no key columns")
	}
	if len(childSpecs(steps)) > 0 && len(q.Keys) > 1 {
		return nil, errors.New("json_flatten_child does not support tables with several key columns")
	}
	out := &previewReply{Rows: make([]previewRow, len(q.Rows)), Children: map[string]int{}}
	at := make([]int, len(q.Rows))
	for i := range at {
		at[i] = i
	}
	if err := out.run(ctx, q, nil, at, true); err != nil {
		return nil, err
	}
	if len(steps) == 0 {
		out.Columns = out.ColumnsIn
		for i := range out.Rows {
			out.Rows[i].After = out.Rows[i].Before
		}
		return out, nil
	}
	return out, out.run(ctx, q, steps, at, false)
}

// run sends the rows at these places through the steps, and halves of them while some row does not work.
func (p *previewReply) run(ctx context.Context, q previewQuestion, steps []Step, at []int, before bool) error {
	tb := &TableBatch{Schema: "preview", Table: "t", PrimaryKeys: q.Keys, SchemaID: 1}
	w := &Writer{tokens: exampleTokens(), schemas: &schemas{byID: map[int64][]SourceColumn{1: q.Columns}}, srcSch: map[string]*arrow.Schema{}}
	var evs []Event
	for i, place := range at {
		tb.Raws = append(tb.Raws, string(q.Rows[place]))
		evs = append(evs, Event{Op: 'I', Task: int32(i), End: int32(len(q.Rows[place]))})
	}
	res, err := w.transform(ctx, tb, evs, steps, previewTransformer, nil)
	var bad *badMessage
	if ctx.Err() != nil || err != nil && !errors.As(err, &bad) {
		return err
	}
	if err != nil {
		if len(at) == 1 {
			p.Rows[at[0]].Error = previewWords(err)
			return nil
		}
		half := len(at) / 2
		return errors.Join(p.run(ctx, q, steps, at[:half], before), p.run(ctx, q, steps, at[half:], before))
	}
	defer res.Release()
	for _, c := range res.Children {
		for _, r := range c.Recs {
			p.Children[c.Name] += int(r.NumRows())
		}
	}
	next := 0
	for _, rec := range res.Recs {
		var text bytes.Buffer
		if err := array.RecordToJSON(rec, &text); err != nil {
			return errors.New("the rows cannot be shown")
		}
		for dec := json.NewDecoder(&text); dec.More(); next++ {
			row := map[string]json.RawMessage{}
			if err := dec.Decode(&row); err != nil || next >= len(at) {
				return errors.New("the rows cannot be shown")
			}
			if kept := row[misfitsColumn]; before && len(kept) > 0 && string(kept) != "null" {
				p.Rows[at[next]].Misfits = misfitNames(kept)
			}
			delete(row, misfitsColumn)
			line, _ := json.Marshal(row)
			if before {
				p.Rows[at[next]].Before = line
			} else {
				p.Rows[at[next]].After = line
			}
		}
	}
	return p.columns(res.Schema, before)
}

func (p *previewReply) columns(sc *arrow.Schema, before bool) error {
	ice, err := icebergFromArrow(sc, nil)
	if err != nil {
		return err
	}
	into := &p.Columns
	if before {
		into = &p.ColumnsIn
	}
	have := map[string]bool{misfitsColumn: true}
	for _, c := range *into {
		have[c.Name] = true
	}
	for _, f := range ice.Fields() {
		if !have[f.Name] {
			*into = append(*into, previewColumn{f.Name, f.Type.String()})
		}
	}
	return nil
}

func misfitNames(kept json.RawMessage) (names []string) {
	var text string
	var values map[string]json.RawMessage
	if json.Unmarshal(kept, &text) == nil && json.Unmarshal([]byte(text), &values) == nil {
		for name := range values {
			names = append(names, name)
		}
	}
	return names
}

// previewWords is the error without the SQL around the step. It goes only to the person who sees the rows anyway.
func previewWords(err error) string {
	text, _, _ := strings.Cut(err.Error(), " (sql: ")
	text, _, _ = strings.Cut(text, "\n")
	return truncate(strings.TrimPrefix(text, "transform: "), 300)
}
