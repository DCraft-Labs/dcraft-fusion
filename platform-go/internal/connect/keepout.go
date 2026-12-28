package connect

import (
	"context"
	"errors"
	"fmt"

	"github.com/cespare/xxhash/v2"
	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
)

// guard makes live changes win over loaded rows. While a load runs it records which keys
// changed; a loaded row for such a key is older and is left out.
type guard struct {
	rdb     *redis.Client
	base    string
	open    bool
	checked bool
}

func newGuard(rdb *redis.Client, conn string) *guard {
	return &guard{rdb: rdb, base: "fusion:connect:guard:" + conn}
}

// load tells one load of a table from another. In a higher epoch the source begins again. The capture
// worker can also begin again in the same epoch: its loads then differ in the time they began.
type load struct {
	epoch uint64
	began int64 // 0 when the source does not tell
}

func loadOf(m contract.Message) load {
	if m.Snapshot { // the capture worker. The feed of this package always raises the epoch, and its TS is only the clock
		return load{m.Epoch, m.TS}
	}
	return load{epoch: m.Epoch}
}

// isNew tells whether snapshot_begin starts a new load. Otherwise the same one was announced again.
func (g *guard) isNew(ctx context.Context, table string, l load) (bool, error) {
	was, err := g.rdb.HGet(ctx, g.base+":epochs", table).Result()
	if errors.Is(err, redis.Nil) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("Redis: %w", err)
	}
	var old load
	_, _ = fmt.Sscan(was, &old.epoch, &old.began) // an older version stored only the epoch
	return l.epoch > old.epoch || l.epoch == old.epoch && old.began != 0 && l.began != 0 && l.began != old.began, nil
}

// begin starts a load of a table. When it was announced again, what was noted still counts. In a
// new one changes may have been missed since: the loaded rows are newer. also is stored with it.
func (g *guard) begin(ctx context.Context, table string, l load, isNew bool, also func(redis.Pipeliner)) error {
	_, err := g.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		if isNew {
			p.Del(ctx, g.base+":keys:"+table)
			p.HDel(ctx, g.emptied(), table)
			p.HSet(ctx, g.base+":epochs", table, fmt.Sprint(l.epoch, " ", l.began))
		}
		p.Set(ctx, g.base, "1", 0)
		also(p)
		return nil
	})
	if err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	g.open, g.checked = true, true
	return nil
}

func (g *guard) end(ctx context.Context) error {
	tables, err := g.rdb.SMembers(ctx, g.base+":tables").Result()
	if err != nil {
		return err
	}
	keys := []string{g.base, g.base + ":tables", g.base + ":epochs", g.reloads(), g.emptied()}
	for _, t := range tables {
		keys = append(keys, g.base+":keys:"+t)
	}
	g.open, g.checked = false, true
	return g.rdb.Del(ctx, keys...).Err()
}

func (g *guard) isOpen(ctx context.Context) (bool, error) {
	if !g.checked {
		n, err := g.rdb.Exists(ctx, g.base).Result()
		if err != nil {
			return false, fmt.Errorf("Redis: %w", err)
		}
		g.open, g.checked = n > 0, true
	}
	return g.open, nil
}

func hashes(keys []string) []any {
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = xxhash.Sum64String(k)
	}
	return out
}

// changed notes live changes. It happens before they are written, so none can be forgotten.
func (g *guard) changed(ctx context.Context, table string, keys []string) error {
	open, err := g.isOpen(ctx)
	if err != nil || !open || len(keys) == 0 {
		return err
	}
	_, err = g.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.SAdd(ctx, g.base+":tables", table)
		p.SAdd(ctx, g.base+":keys:"+table, hashes(keys)...)
		return nil
	})
	return err
}

// replaced tells for each loaded key whether a live change came first.
func (g *guard) replaced(ctx context.Context, table string, keys []string) ([]bool, error) {
	open, err := g.isOpen(ctx)
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	if !open {
		// Loaded rows without a beginning: an older worker sent them. Protect from here on.
		if err := g.rdb.Set(ctx, g.base, "1", 0).Err(); err != nil {
			return nil, err
		}
		g.open = true
		return make([]bool, len(keys)), nil
	}
	return g.rdb.SMIsMember(ctx, g.base+":keys:"+table, hashes(keys)...).Result()
}
