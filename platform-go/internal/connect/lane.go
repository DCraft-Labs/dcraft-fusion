package connect

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

// lane returns where the messages for a kind of destination go: stream prefix and the set in
// which its reader finds connections. The Rust worker has the same rule (bridge/stream.rs).
func lane(destKind string) (prefix, active string) {
	switch kind := strings.ToLower(destKind); {
	case strings.Contains(kind, "iceberg"):
		return env("LAKE_STREAM_PREFIX", "fusion:sink:stream:"), env("LAKE_ACTIVE_SET", "fusion:sink:active_connections")
	case kind == "postgres" || kind == "postgresql":
		return env("STREAM_PREFIX", "fusion:transforms:stream:"), env("ACTIVE_SET", "fusion:transforms:active_connections")
	}
	return streamPrefix(), activeSet()
}

func streamPrefix() string { return env("CONNECT_STREAM_PREFIX", "fusion:connect:stream:") }
func activeSet() string    { return env("CONNECT_ACTIVE_SET", "fusion:connect:active_connections") }

// send puts messages of one connection into its stream, in their order: all of them, or none.
func (f *Feed) send(ctx context.Context, r route, all ...contract.Message) error {
	prefix, active := lane(r.DestKind)
	if r.DestKind == "" { // a message for the whole connection
		prefix, active = lane(f.kindOf(r.ConnectionID))
	}
	conn := all[0].ConnectionID
	key := prefix + conn
	if err := f.waitForRoom(ctx, key); err != nil {
		return err
	}
	texts := make([]string, len(all))
	spread.Each(len(all), 1, func(i int) {
		m := all[i]
		if m.TransformSteps == nil {
			m.TransformSteps = []json.RawMessage{}
		}
		if m.PrimaryKeys == nil {
			m.PrimaryKeys = []string{}
		}
		texts[i] = encoded(m)
	})
	_, err := f.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for _, text := range texts {
			p.XAdd(ctx, &redis.XAddArgs{Stream: key, Values: []any{"task", text}})
		}
		p.SAdd(ctx, active, conn)
		return nil
	})
	if err != nil {
		return fmt.Errorf("Redis did not store the changes: %w", err)
	}
	f.alive()
	return nil
}

func (f *Feed) kindOf(conn string) string {
	for _, t := range f.a.Tables {
		for _, r := range t.Routes {
			if r.ConnectionID == conn {
				return r.DestKind
			}
		}
	}
	return ""
}

// waitForRoom holds the source back while its reader is behind, and removes finished messages.
func (f *Feed) waitForRoom(ctx context.Context, key string) error {
	for {
		n, err := f.rdb.XLen(ctx, key).Result()
		if err != nil {
			return fmt.Errorf("Redis cannot be reached: %w", err)
		}
		if n > maxQueued/5 {
			trim(ctx, f.rdb, key)
			n, _ = f.rdb.XLen(ctx, key).Result()
		}
		if n <= maxQueued {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// trim removes only entries that every consumer group has read and acknowledged.
func trim(ctx context.Context, rdb *redis.Client, key string) {
	groups, err := rdb.XInfoGroups(ctx, key).Result()
	if err != nil || len(groups) == 0 {
		return
	}
	oldest := ""
	for _, g := range groups {
		at := g.LastDeliveredID
		pending, err := rdb.XPending(ctx, key, g.Name).Result()
		if err != nil {
			return
		}
		if pending.Count > 0 {
			at = pending.Lower
		}
		if oldest == "" || earlier(at, oldest) {
			oldest = at
		}
	}
	rdb.XTrimMinID(ctx, key, oldest)
}

func earlier(a, b string) bool {
	var am, as, bm, bs uint64
	_, _ = fmt.Sscanf(a, "%d-%d", &am, &as)
	_, _ = fmt.Sscanf(b, "%d-%d", &bm, &bs)
	return am < bm || am == bm && as < bs
}
