package proof

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

const (
	repairRows   = 200 // in one message
	repairRounds = 3
)

// repaired says what became of the rows that differed.
type repaired struct {
	Sent   int    `json:"sent"`  // rows that were loaded or removed again
	Fixed  int    `json:"fixed"` // equal afterwards
	Left   int    `json:"left"`
	Reason string `json:"reason"` // why it stopped early
}

// fix is one row to send again.
type fix struct {
	Key    map[string]any `json:"key"`            // as contract/README.md writes values
	Look   []any          `json:"look,omitempty"` // the key as the database itself reads it, in the order of "keys"
	Delete bool           `json:"delete"`
	Row    map[string]any `json:"row,omitempty"` // of a source of the connect service; others are read by the control plane
}

// repair loads the rows that differ again, through the same stream as every change, so the writer
// treats them like a change of the source. The place of the source is taken before its row is
// read: a change that happens meanwhile comes after it in the stream, and wins.
func (c *comparison) repair(ctx context.Context, t *task) error {
	r := &repaired{}
	c.out.Repair = r
	if c.plan.doc != nil {
		r.Reason, r.Left = "single documents of a vector store cannot be loaded again, because the store has no keys. Load the table again instead", len(c.kept)
		return nil
	}
	if len(c.kept) == 0 {
		return nil
	}
	found, before := *c.out, len(c.kept)
	left := slices.Sorted(maps.Keys(c.kept))
	for range repairRounds {
		entry, err := c.send(ctx, left, r)
		if err != nil {
			r.Reason = err.Error()
			break
		}
		if ok, err := c.handled(ctx, entry); err != nil {
			return err
		} else if !ok {
			r.Reason = "the writer did not take the rows in time. They are in its queue"
			break
		}
		c.kept = map[string]string{}
		c.out.Unconfirmed = 0
		if err := c.confirm(ctx, left); err != nil {
			return err
		}
		if c.out.Unconfirmed > 0 {
			r.Reason = "some rows could not be compared again after they were sent"
		}
		left = slices.Sorted(maps.Keys(c.kept))
		if len(left) == 0 {
			break
		}
	}
	// What was found stays in the result; what is left now is told beside it.
	notes, unsure := c.out.Notes, c.out.Unconfirmed
	*c.out = found
	c.out.Notes, c.out.Repair = notes, r
	r.Left = len(left)
	if unsure > r.Left {
		r.Left = unsure
	}
	r.Fixed = before - min(r.Left, before)
	return nil
}

func (c *comparison) send(ctx context.Context, keys []string, r *repaired) (entry string, err error) {
	at, err := c.place(ctx)
	if err != nil {
		return "", err
	}
	fixes, err := c.fixes(ctx, keys)
	if err != nil {
		return "", err
	}
	for part := range slices.Chunk(fixes, repairRows) {
		var out struct {
			Entry string `json:"entry"`
			Sent  int    `json:"sent"`
		}
		if _, err := c.cp.Do(ctx, http.MethodPost, jobPath(c.job, "repair"), nil, map[string]any{"rows": part, "epoch": at.Epoch, "pos": at.Pos,
			"keys": c.plan.sourceKeys(), "binary": c.plan.binaryKeys()}, &out); err != nil {
			return "", refusal(err)
		}
		r.Sent += out.Sent
		entry = out.Entry
	}
	return entry, nil
}

// place is how far the source is before its rows are read. No epoch: the one of the stream.
func (c *comparison) place(ctx context.Context) (mark, error) {
	if _, ok := c.src.(*connectSource); ok {
		// What the reader has sent so far. A change after it comes later in the stream.
		_, read, err := c.copyPosition(ctx)
		if err == nil && read == nil {
			err = errors.New("nothing says how far the source was read")
		}
		if err != nil {
			return mark{}, err
		}
		_, safe, err := connect.SourceState(read.State)
		return mark{read.Epoch, safe}, err
	}
	at, err := c.src.mark(ctx)
	if err != nil {
		return mark{}, err
	}
	up, ok := at.(connect.UpTo)
	if !ok {
		return mark{}, errors.New("this source has no positions")
	}
	return mark{Pos: contract.Pos(up)}, nil
}

// sourceName is what the source calls a column. Fields of a document keep their name.
func (c column) sourceName() string { return cmp.Or(c.src.name, c.lake) }

func (p *plan) sourceKeys() []string {
	out := make([]string, len(p.keys))
	for i, k := range p.keys {
		out[i] = p.columns[k].sourceName()
	}
	return out
}

func (p *plan) binaryKeys() []string {
	out := []string{}
	for _, k := range p.keys {
		if p.columns[k].src.kind == kBytes {
			out = append(out, p.columns[k].sourceName())
		}
	}
	return out
}

// fixes decides what each row needs. Rows of erased people are only ever removed.
func (c *comparison) fixes(ctx context.Context, keys []string) ([]fix, error) {
	var rows map[string]map[string]any
	if s, ok := c.src.(*connectSource); ok {
		var err error
		if rows, err = s.rows(ctx, keys); err != nil {
			return nil, err
		}
	}
	now, err := c.src.byKeys(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make([]fix, 0, len(keys))
	for _, key := range keys {
		one := fix{Key: map[string]any{}}
		for i, v := range splitKey(key, len(c.plan.keys)) {
			col := c.plan.columns[c.plan.keys[i]]
			name, text := col.sourceName(), contractText(col, v)
			one.Key[name] = text
			if m, ok := c.src.(*mongoSource); col.src.kind == kWhole || ok && m.idType == bson.TypeInt64 {
				one.Key[name] = json.Number(text)
			}
			if col.src.kind == kBytes {
				one.Look = append(one.Look, v) // base64
			} else if s, ok := c.src.(*sqlSource); ok {
				one.Look = append(one.Look, s.arg(col.src, keyText(col, v)))
			} else {
				one.Look = append(one.Look, v)
			}
		}
		r, there := now[key]
		one.Delete = !there || r.suppressed
		if rows != nil && !one.Delete {
			row, ok := rows[key]
			if !ok {
				continue // it changed just now; the change itself is on its way
			}
			for name := range one.Key {
				one.Key[name] = row[name]
			}
			one.Row = make(map[string]any, len(row))
			for name, v := range row {
				if c.plan.chosen.copies(name) { // what is left out must not leave this process
					one.Row[name] = v
				}
			}
		}
		out = append(out, one)
	}
	return out, nil
}

// handled waits until the writer is done with a message.
func (c *comparison) handled(ctx context.Context, entry string) (bool, error) {
	if entry == "" {
		return true, nil
	}
	for until := time.Now().Add(catchUpTime); time.Now().Before(until); {
		var told struct {
			Handled bool `json:"handled"`
		}
		_, err := c.cp.Do(ctx, http.MethodGet, jobPath(c.job, "position")+"&entry="+url.QueryEscape(entry), nil, nil, &told)
		if err == nil && told.Handled {
			return true, nil
		}
		rest(ctx, 3*time.Second)
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	return false, nil
}

// rows reads rows as the connect service would send them.
func (s *connectSource) rows(ctx context.Context, keys []string) (map[string]map[string]any, error) {
	out, m := map[string]map[string]any{}, newMaker(s.plan)
	if f, ok := s.src.(connect.Finder); ok {
		for part := range slices.Chunk(keys, keysPerQuery) {
			found, err := f.Find(ctx, s.w, s.asked(part))
			if err != nil {
				return nil, said(err)
			}
			for _, row := range found {
				out[s.record(m, row).key] = row
			}
		}
		return out, nil
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	err := connect.ReadWhole(ctx, s.src, s.w, func(connect.Table) {}, func(changes []connect.Change) error {
		for _, ch := range changes {
			row := ch.Row
			if ch.Op == "DELETE" {
				row = ch.Key
			}
			if key := s.record(m, row).key; want[key] {
				if delete(out, key); ch.Op != "DELETE" {
					out[key] = row
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, said(fmt.Errorf("read rows of the source: %w", err))
	}
	return out, nil
}
