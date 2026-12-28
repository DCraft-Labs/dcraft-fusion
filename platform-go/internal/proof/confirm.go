package proof

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

const (
	catchUpTime = 10 * time.Minute // for the lake to receive what the source had
	mostRounds  = 4
)

// seen is what one side has for one key.
type seen struct {
	sum   sum
	rows  int
	parts []uint64
}

// narrow reads the unequal segments again on both sides and returns the keys that differ.
func (c *comparison) narrow(ctx context.Context, seg *segments, unequal []int) ([]string, error) {
	wanted, rows := map[int]bool{}, int64(0)
	for _, i := range unequal {
		rows += max(seg.src[i].rows, seg.dst[i].rows)
		if len(wanted) > 0 && rows > maxNarrowed {
			c.out.Truncated = true
			c.out.note("%d of %d unequal segments were examined. The counts of differences are at least these.", len(wanted), len(unequal))
			break
		}
		wanted[i] = true
	}
	src, dst := map[string]seen{}, map[string]seen{}
	collect := func(into map[string]seen, r record) {
		s := into[r.key]
		s.sum.add(r.sum)
		s.rows++
		into[r.key] = s
	}
	keep := func(page []record) error {
		for _, r := range page {
			if !r.suppressed && !r.old && !r.outside && wanted[seg.find(r.key)] {
				collect(src, r)
			}
		}
		return nil
	}
	if seg.byHash {
		if err := c.eachPage(ctx, nil, nil, keep); err != nil {
			return nil, err
		}
	} else {
		late := false
		for _, i := range unequal {
			if !wanted[i] {
				continue
			}
			if !late {
				after, to := seg.bounds(i)
				err := c.eachPage(ctx, after, to, keep)
				if late = errors.Is(err, errTime); err != nil && !late {
					return nil, err
				}
			}
			if late {
				delete(wanted, i)
			}
		}
		if late {
			c.out.Truncated = true
			c.out.note("The time limit was reached with %d of %d unequal segments examined. The counts of differences are at least these.", len(wanted), len(unequal))
			if len(wanted) == 0 {
				return nil, nil
			}
		}
	}
	err := c.copy.scan(ctx, c.plan, seg.cover(unequal, wanted), func(r record) error {
		if i := seg.find(r.key); i >= 0 && wanted[i] {
			collect(dst, r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []string
	for key, s := range src {
		if d := dst[key]; (s.sum != d.sum || s.rows != d.rows) && wanted[seg.find(key)] {
			out = append(out, key)
		}
	}
	for key, s := range dst {
		if _, ok := src[key]; ok {
			continue
		}
		if c.forget != "" {
			c.out.NotJudged += int64(s.rows)
			continue
		}
		out = append(out, key)
	}
	if c.out.NotJudged > 0 {
		c.out.note("%d rows are only in %s. They were not judged: %s.", c.out.NotJudged, c.copy.label(), c.forget)
	}
	if len(out) > maxSuspects {
		c.out.Truncated = true
		c.out.note("%d keys looked different at first and %d of them were checked. The counts of differences are at least these.", len(out), maxSuspects)
		out = out[:maxSuspects]
	}
	return out, nil
}

// cover is the range of keys that holds the wanted segments.
func (s *segments) cover(unequal []int, wanted map[int]bool) (in span) {
	if s.byHash {
		return in
	}
	first, last := -1, -1
	for _, i := range unequal { // in rising order
		if wanted[i] {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	in.from, _ = s.bounds(first)
	_, in.to = s.bounds(last)
	return in
}

// confirm looks at single keys until each is equal, or is the same difference twice in a row.
//
// One look: read the row at the source, note the end of the source's log, wait until the lake
// has everything up to there, read the lake, read the source again. If the row is the same in
// both source reads, the lake had every chance to have it too.
func (c *comparison) confirm(ctx context.Context, keys []string) error {
	before := map[string]string{}
	moving := 0
	c.plan.detail, c.plan.anyAge = true, true
	defer func() { c.plan.detail, c.plan.anyAge = false, false }()
	var first map[string]record
	for range mostRounds {
		if len(keys) == 0 {
			break
		}
		var err error
		if first == nil { // later rounds start with the last read of the round before
			if first, err = c.src.byKeys(ctx, keys); err != nil {
				return fmt.Errorf("read rows of the source: %w", err)
			}
		}
		at, err := c.src.mark(ctx)
		if err != nil {
			c.out.note("Differences could not be confirmed: %v.", err)
			break
		}
		ok, err := c.waitForCopy(ctx, at)
		if err != nil {
			return err
		}
		if !ok {
			c.out.note("Differences could not be confirmed: nothing said in time that %s has all changes up to the source position %v.", c.copy.label(), at)
			break
		}
		if err := c.copy.refresh(ctx); err != nil {
			return err
		}
		in, err := c.copyKeys(ctx, keys)
		if err != nil {
			return err
		}
		second, err := c.src.byKeys(ctx, keys)
		if err != nil {
			return fmt.Errorf("read rows of the source: %w", err)
		}
		var open []string
		moving = 0
		for _, key := range keys {
			a, inA := first[key]
			b, inB := second[key]
			if inA != inB || !a.same(b) {
				delete(before, key)
				open = append(open, key)
				moving++
				continue
			}
			kind := difference(a, inA && !a.suppressed && !a.old, in[key])
			switch {
			case kind == "":
			case before[key] == kind:
				c.found(kind, key, a.parts, in[key].parts)
			default:
				before[key] = kind
				open = append(open, key)
			}
		}
		keys, first = open, second
	}
	c.out.Unconfirmed = len(keys)
	if moving > 0 && len(keys) > 0 {
		c.out.note("%d rows kept changing at the source while they were compared.", moving)
	}
	return nil
}

func difference(src record, exists bool, dst seen) string {
	switch {
	case !exists && dst.rows == 0:
		return ""
	case !exists:
		return "extra"
	case dst.rows == 0:
		return "missing"
	case dst.rows > 1:
		return "duplicate"
	case dst.sum != src.sum:
		return "different"
	}
	return ""
}

func (c *comparison) found(kind, key string, src, dst []uint64) {
	switch kind {
	case "extra":
		c.out.Extra++
	case "missing":
		c.out.Missing++
	case "duplicate":
		c.out.Duplicates++
	case "different":
		c.out.Different++
		for i := range min(len(src), len(dst)) {
			if src[i] != dst[i] {
				c.out.ByColumn[c.plan.columns[i].lake]++
			}
		}
	}
	if c.kept != nil {
		c.kept[key] = kind
	}
	if len(c.out.Differing) < maxListed {
		if h := hashKey(key); h != "" {
			c.out.Differing = append(c.out.Differing, differingKey{kind, h})
		}
	}
}

func (c *comparison) copyKeys(ctx context.Context, keys []string) (map[string]seen, error) {
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	out := map[string]seen{}
	err := c.copy.find(ctx, c.plan, keys, func(r record) error {
		if want[r.key] {
			s := out[r.key]
			s.sum.add(r.sum)
			s.rows++
			s.parts = r.parts
			out[r.key] = s
		}
		return nil
	})
	return out, err
}

// mark is how far a copy is.
type mark struct {
	Epoch uint64
	Pos   contract.Pos
}

func (m mark) reached(goal mark) bool {
	if m.Epoch != 0 && goal.Epoch != 0 && m.Epoch != goal.Epoch {
		return m.Epoch > goal.Epoch
	}
	return m.Pos.Compare(goal.Pos) >= 0
}

// reader is how far the connect service has read the source.
type reader struct {
	Epoch uint64          `json:"epoch"`
	State json.RawMessage `json:"state"`
}

// copyPosition is what the writer reports, or what the copy itself records if that is further.
func (c *comparison) copyPosition(ctx context.Context) (at mark, read *reader, err error) {
	var told struct {
		Epoch   uint64        `json:"epoch"`
		SafePos *contract.Pos `json:"safe_pos"`
		Reader  *reader       `json:"reader"`
		Loading bool          `json:"loading"`
	}
	_, err = c.cp.Do(ctx, http.MethodGet, jobPath(c.job, "position"), nil, nil, &told)
	if err == nil && told.Loading {
		return mark{}, nil, errLoading
	}
	if err == nil && told.SafePos != nil {
		at = mark{told.Epoch, *told.SafePos}
	}
	if own, ok := c.copy.position(c.job.ConnectionID); ok && (own.Epoch > at.Epoch || own.Epoch == at.Epoch && own.Pos.Compare(at.Pos) > 0) {
		at, err = own, nil
	}
	return at, told.Reader, err
}

// errLoading means that the first load, or a reload, is still bringing rows.
var errLoading = errors.New("the table is being loaded")

func parsePos(s string, pos *contract.Pos) bool {
	n, err := fmt.Sscanf(s, "[%d,%d,%d]", &pos[0], &pos[1], &pos[2])
	return err == nil && n == 3
}

// waitForCopy waits until everything that the source had at the mark is in the copy.
func (c *comparison) waitForCopy(ctx context.Context, at connect.Mark) (bool, error) {
	if c.at != nil && c.at.LagMinutes > 0 { // another tool: it tells nobody how far it is
		rest(ctx, time.Duration(c.at.LagMinutes)*time.Minute)
		return ctx.Err() == nil, ctx.Err()
	}
	_, connector := c.src.(*connectSource)
	if d, ok := c.src.(*docSource); ok {
		_, connector = d.source.(*connectSource)
	}
	var goal *mark
	if up, ok := at.(connect.UpTo); ok && !connector {
		goal = &mark{Pos: contract.Pos(up)}
	}
	until := time.Now().Add(catchUpTime)
	silent := time.Now().Add(time.Minute) // an older writer never reports a position
	for {
		_ = c.copy.refresh(ctx)
		now, read, err := c.copyPosition(ctx)
		if goal == nil && err == nil && read != nil {
			state, safe, bad := connect.SourceState(read.State)
			if bad != nil {
				return false, nil
			}
			passed, err := at.Passed(ctx, state, safe)
			if err != nil {
				return false, said(err)
			}
			if passed {
				goal = &mark{read.Epoch, safe}
			}
		}
		if connector && goal != nil && now.Epoch > goal.Epoch { // the source started over
			goal = nil
		}
		if goal != nil && err == nil && now.Pos != (contract.Pos{}) && now.reached(*goal) {
			c.out.Epoch, c.out.SafePos = now.Epoch, &now.Pos
			return true, nil
		}
		if errors.Is(err, errLoading) {
			silent = time.Now().Add(time.Minute)
		}
		if time.Now().After(until) || now.Pos == (contract.Pos{}) && time.Now().After(silent) {
			return false, nil
		}
		rest(ctx, 5*time.Second)
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
}
