package connect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
)

// The source emptied a table while it was loaded. Rows of the load that were read before that can
// still arrive, and must not come back into the table. So the guard notes the place in the log.

type place struct {
	epoch uint64
	pos   contract.Pos
}

func (p place) before(q place) bool {
	return p.epoch < q.epoch || p.epoch == q.epoch && p.pos.Compare(q.pos) < 0
}

func (g *guard) emptied() string { return g.base + ":emptied" }

// emptiedAt returns the zero place for a table that was not emptied since its load began.
func (g *guard) emptiedAt(ctx context.Context, table string) (at place, err error) {
	if open, err := g.isOpen(ctx); err != nil || !open {
		return at, err
	}
	was, err := g.rdb.HGet(ctx, g.emptied(), table).Result()
	if errors.Is(err, redis.Nil) {
		return at, nil
	}
	if err != nil {
		return at, fmt.Errorf("Redis: %w", err)
	}
	if _, err := fmt.Sscan(was, &at.epoch, &at.pos[0], &at.pos[1], &at.pos[2]); err != nil {
		return at, Fatal(fmt.Errorf("the place where a table was emptied cannot be read: %w", err))
	}
	return at, nil
}

// truncate handles the message that the source table was emptied.
func (d *delivery) truncate(ctx context.Context, e entry) error {
	name, now := guardName(e.msg), place{e.msg.Epoch, e.msg.SafePos}
	was, err := d.guard.emptiedAt(ctx, name)
	if err != nil {
		return err
	}
	if was != (place{}) && !was.before(now) {
		return nil // the same message again; newer rows are already there
	}
	t, err := d.target(ctx, e)
	if err != nil {
		return err
	}
	var tables struct {
		Tables []copied `json:"tables"`
	}
	if _, err := d.w.CP.Do(ctx, http.MethodGet, "/connect/connections/"+d.conn+"/tables", nil, nil, &tables); err != nil {
		return fmt.Errorf("asking whether %s may be emptied: %w", t.ref(), err)
	}
	if slices.ContainsFunc(tables.Tables, func(c copied) bool {
		return c.Shared && tableKey(c.SourceSchema, c.SourceTable) == tableKey(e.msg.SourceSchema, e.msg.SourceTable)
	}) {
		d.alert(ctx, "connect_not_emptied", "warning", "A table was emptied at the source, but not at the destination",
			t.ref()+" also holds rows of another table, so nothing was removed from it. Give each source table a table of its own.", 1)
		return nil
	}
	if err := d.dest.Truncate(ctx, t.out); err != nil {
		return fmt.Errorf("emptying %s: %w", t.ref(), err)
	}
	if err := d.allArrived(ctx, t.ref(), ""); err != nil {
		return err
	}
	if d.guard.open {
		if err := d.w.Redis.HSet(ctx, d.guard.emptied(), name, fmt.Sprint(now.epoch, " ", now.pos[0], " ", now.pos[1], " ", now.pos[2])).Err(); err != nil {
			return fmt.Errorf("Redis: %w", err)
		}
	}
	return nil
}
