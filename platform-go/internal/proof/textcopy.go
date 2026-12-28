package proof

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"

	"dcraft/platform/internal/connect"
)

const (
	keysPerRead = 2000   // hashes in one query of a destination
	keysByScan  = 20_000 // more keys are looked for by reading the whole table
)

// textCopy is read as text.
type textCopy struct {
	storedCopy
	r connect.TextReader
}

func (c *textCopy) scan(ctx context.Context, p *plan, _ span, each func(record) error) error {
	r := connect.Reading{}
	if p.recent >= 0 && !p.anyAge && p.misfits == "" {
		if col := c.column(p.columns[p.recent].lake); col != nil && slices.Contains([]string{connect.Date, connect.Timestamp, connect.Timestamptz}, col.Type) {
			r.Since = &connect.Since{Column: *col, At: time.UnixMicro(p.since)}
		}
	}
	return c.read(ctx, p, r, each)
}

func (c *textCopy) find(ctx context.Context, p *plan, keys []string, each func(record) error) error {
	first := p.columns[p.keys[0]]
	col := c.column(first.lake)
	// Only types whose text is the same on both sides, letter by letter.
	exact := col != nil && (first.form == fNumber && (col.Type == connect.Int || col.Type == connect.Long) || first.form == fText && col.Type == connect.String)
	if !exact || len(keys) > keysByScan {
		return c.read(ctx, p, connect.Reading{}, each)
	}
	var hashes []string
	seen := map[string]bool{}
	for _, k := range keys {
		if v := splitKey(k, len(p.keys))[0]; !seen[v] {
			seen[v] = true
			h := sha256.Sum256([]byte(v))
			hashes = append(hashes, hex.EncodeToString(h[:]))
		}
	}
	for part := range slices.Chunk(hashes, keysPerRead) {
		if err := c.read(ctx, p, connect.Reading{First: col, Hashes: part}, each); err != nil {
			return err
		}
	}
	return nil
}

func (c *textCopy) read(ctx context.Context, p *plan, r connect.Reading, each func(record) error) error {
	r.Table = c.t
	names := p.names()
	misfits, deleted := -1, -1
	if p.misfits != "" {
		misfits, names = len(names), append(names, p.misfits)
	}
	if p.deleted != "" {
		deleted, names = len(names), append(names, p.deleted)
	}
	for _, n := range names {
		col := c.column(n)
		if col == nil {
			return fmt.Errorf("the copy no longer has the column %q", n)
		}
		r.Columns = append(r.Columns, *col)
	}
	m := newMaker(p)
	err := c.r.ReadRows(ctx, r, func(row [][]byte) error {
		if deleted >= 0 && row[deleted] != nil && isDeleted(string(row[deleted])) {
			return nil
		}
		for i := range p.columns {
			if row[i] == nil {
				m.set(i, "", true)
			} else {
				m.set(i, p.columns[i].form.canon(string(row[i])), false)
			}
		}
		if misfits >= 0 && row[misfits] != nil {
			m.misfits(string(row[misfits]))
		}
		if one := m.record(); !one.old && !one.outside {
			return each(one)
		}
		return nil
	})
	return said(err)
}

// isDeleted reads the mark that other tools leave: a time, or a word for yes.
func isDeleted(mark string) bool {
	switch strings.ToLower(strings.TrimSpace(mark)) {
	case "", "false", "f", "0", "no", "n":
		return false
	}
	return true
}

// arrowCopy is read in record batches.
type arrowCopy struct {
	storedCopy
	r connect.ArrowReader
}

func (c *arrowCopy) scan(ctx context.Context, p *plan, _ span, each func(record) error) error {
	r := connect.Reading{Table: c.t}
	for _, n := range append(p.names(), p.misfits, p.deleted) {
		if n == "" {
			continue
		}
		col := c.column(n)
		if col == nil {
			return fmt.Errorf("the copy no longer has the column %q", n)
		}
		r.Columns = append(r.Columns, *col)
	}
	return said(c.r.ReadBatches(ctx, r, func(rec arrow.RecordBatch) error { return readBatch(rec, p, each) }))
}

func (c *arrowCopy) find(ctx context.Context, p *plan, _ []string, each func(record) error) error {
	return c.scan(ctx, p, span{}, each)
}
