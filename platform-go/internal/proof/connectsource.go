package proof

import (
	"context"
	"errors"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/worker"
)

// mostKeys is how many keys are held in memory of a source that gives a key several times. A
// larger table is read in several passes.
const mostKeys = 1_500_000

// connectSource is a source of the connect service: SQL Server, Oracle, Kafka or files.
type connectSource struct {
	src    connect.Comparable
	w      connect.Wanted
	traits connect.Traits
	plan   *plan
	who    *people
	person string
	number bool
	most   int
	stopAt time.Time
}

var kindOf = map[string]kind{connect.Boolean: kBool, connect.Int: kWhole, connect.Long: kWhole, connect.Float: kReal32, connect.Double: kReal64,
	connect.Decimal: kDecimal, connect.Date: kDate, connect.Time: kClock, connect.Timestamp: kMoment, connect.Timestamptz: kMomentZone,
	connect.String: kText, connect.Binary: kBytes, connect.Struct: kJSON, connect.List: kJSON}

func openConnect(ctx context.Context, t *task, fields fieldList, who *people) (_ source, _ *plan, err error) {
	src, err := connect.OpenComparable(ctx, t.Source.Kind, t.Source.Settings)
	if err != nil {
		return nil, nil, said(err)
	}
	defer func() {
		if err != nil {
			_ = src.Close()
		}
	}()
	s := &connectSource{src: src, who: who, most: mostKeys,
		w: connect.Wanted{Schema: t.SourceSchema, Name: t.SourceTable, Keys: t.PrimaryKeys, Cursor: t.Cursor}}
	if s.traits, err = src.Traits(ctx, s.w); err != nil {
		return nil, nil, said(err)
	}
	var cols []sourceColumn
	for _, c := range t.Columns {
		if !strings.HasPrefix(c.Name, "_cdc_") {
			cols = append(cols, sourceColumn{name: c.Name, kind: kindOf[c.Type], typeName: c.Type})
		}
	}
	if t.limited {
		t.view.unknown = "our connection does not copy it, so its type at the source is not known here"
	}
	if len(cols) == 0 {
		return nil, nil, worker.Permanent(errors.New("nothing was read from this table yet, so its columns are not known"))
	}
	if s.plan, err = newPlanFor(fields, cols, t.PrimaryKeys, t.Steps, t.Choice, t.view); err != nil {
		return nil, nil, err
	}
	if who.field != "" {
		at := slices.IndexFunc(cols, func(c sourceColumn) bool { return strings.EqualFold(c.name, who.field) })
		if at < 0 {
			return nil, nil, worker.Permanent(errors.New("people were erased from this table, but the source has no such person column"))
		}
		s.person, s.number = cols[at].name, slices.Contains([]kind{kWhole, kDecimal, kReal64}, cols[at].kind)
	}
	return s, s.plan, nil
}

func (s *connectSource) close()       { _ = s.src.Close() }
func (s *connectSource) ranged() bool { return false }

func (s *connectSource) page(context.Context, *string, *string, int) ([]record, error) {
	return nil, errors.New("this source is read as a whole")
}

func (s *connectSource) mark(ctx context.Context) (connect.Mark, error) {
	m, err := s.src.Mark(ctx, s.w)
	return m, said(err)
}

func (s *connectSource) position(context.Context) (contract.Pos, error) {
	return contract.Pos{}, errors.New("this source has marks")
}

func (s *connectSource) record(m *maker, row map[string]any) record {
	for i := range s.plan.columns {
		m.value(i, row[s.plan.columns[i].src.name])
	}
	r := m.record()
	if s.person != "" && row[s.person] != nil {
		r.suppressed = s.who.erased(scalarText(row[s.person]), s.number)
	}
	return r
}

// read gives every row, in the order of the source. gone is true for a delete.
func (s *connectSource) read(ctx context.Context, each func(rows []record, gone []bool) error) error {
	m := newMaker(s.plan)
	var own error // of this function, whatever the source makes of it
	err := connect.ReadWhole(ctx, s.src, s.w, func(connect.Table) {}, func(changes []connect.Change) error {
		if !s.stopAt.IsZero() && time.Now().After(s.stopAt) {
			own = errTime
			return own
		}
		rows, gone := make([]record, len(changes)), make([]bool, len(changes))
		for i, c := range changes {
			row := c.Row
			if gone[i] = c.Op == "DELETE"; gone[i] {
				row = c.Key
			}
			rows[i] = s.record(m, row)
		}
		own = each(rows, gone)
		return own
	})
	if own != nil {
		return own
	}
	return said(err)
}

func (s *connectSource) all(ctx context.Context, each func([]record) error) error {
	if !s.traits.Repeats {
		return s.read(ctx, func(rows []record, gone []bool) error {
			kept := rows[:0]
			for i, r := range rows {
				if !gone[i] {
					kept = append(kept, r)
				}
			}
			return each(kept)
		})
	}
	for pass, passes := 0, 1; pass < passes; pass++ {
		last, many := map[string]record{}, errors.New("too many keys")
		err := s.read(ctx, func(rows []record, gone []bool) error {
			for i, r := range rows {
				if passes > 1 && int(hashOf(r.key)>>20)%passes != pass {
					continue
				}
				if gone[i] {
					delete(last, r.key)
				} else {
					last[r.key] = r
				}
			}
			if pass == 0 && len(last) > s.most {
				return many
			}
			return nil
		})
		if errors.Is(err, many) { // nothing was given on yet, so it can start again
			pass, passes = -1, passes*2
			continue
		}
		if err != nil {
			return err
		}
		page := make([]record, 0, pageRows)
		for _, r := range last {
			if page = append(page, r); len(page) == pageRows {
				if err := each(page); err != nil {
					return err
				}
				page = page[:0]
			}
		}
		if err := each(page); err != nil {
			return err
		}
	}
	return nil
}

func hashOf(key string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(key))
	return h.Sum64()
}

func (s *connectSource) byKeys(ctx context.Context, keys []string) (map[string]record, error) {
	f, ok := s.src.(connect.Finder)
	if !ok {
		return pick(ctx, s, keys)
	}
	out, m := make(map[string]record, len(keys)), newMaker(s.plan)
	for part := range slices.Chunk(keys, keysPerQuery) {
		rows, err := f.Find(ctx, s.w, s.asked(part))
		if err != nil {
			return nil, said(err)
		}
		for _, row := range rows {
			r := s.record(m, row)
			out[r.key] = r
		}
		rest(ctx, 20*time.Millisecond)
	}
	return out, nil
}

// asked writes keys for Find.
func (s *connectSource) asked(keys []string) []map[string]any {
	out := make([]map[string]any, len(keys))
	for i, key := range keys {
		out[i] = map[string]any{}
		for k, v := range splitKey(key, len(s.plan.keys)) {
			c := s.plan.columns[s.plan.keys[k]]
			out[i][c.src.name] = contractText(c, v)
		}
	}
	return out
}

// contractText turns a key value of ours into the text of contract/README.md.
func contractText(c column, v string) string {
	if c.form != fMoment && c.form != fClock {
		return v
	}
	us, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return v
	}
	at := time.UnixMicro(us).UTC()
	switch c.src.kind {
	case kDate:
		return at.Format(time.DateOnly)
	case kClock:
		return at.Format("15:04:05.999999")
	case kMomentZone:
		return at.Format("2006-01-02T15:04:05.999999Z")
	}
	return at.Format("2006-01-02T15:04:05.999999")
}

// wholeSource is a source that can only be read from its start to its end.
type wholeSource interface {
	all(ctx context.Context, each func([]record) error) error
}

// pick finds single rows by reading everything.
func pick(ctx context.Context, src wholeSource, keys []string) (map[string]record, error) {
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	out := make(map[string]record, len(keys))
	err := src.all(ctx, func(page []record) error {
		for _, r := range page {
			if want[r.key] {
				out[r.key] = r
			}
		}
		return nil
	})
	return out, err
}
