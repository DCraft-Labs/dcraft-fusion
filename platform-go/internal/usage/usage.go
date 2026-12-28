// Package usage counts the rows that a writer wrote, for the usage report of the control plane
// (control-plane/app/services/platform/usage.py). The lake writer is counted another way.
package usage

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

const kept = 40 * 24 * time.Hour // the control plane reads it every minute

// Add counts rows of a connection for today. Give it the pipeline that acknowledges the rows: then
// they are counted together, and there is no extra call. It costs two commands per batch.
func Add(ctx context.Context, to redis.Cmdable, connection string, rows int64) {
	add(ctx, to, connection, rows, time.Now())
}

func add(ctx context.Context, to redis.Cmdable, connection string, rows int64, now time.Time) {
	if rows <= 0 {
		return
	}
	key := "fusion:usage:" + connection
	to.HIncrBy(ctx, key, now.UTC().Format(time.DateOnly), rows)
	to.Expire(ctx, key, kept)
}
