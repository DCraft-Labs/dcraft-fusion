package connect

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// The usage report of the control plane needs the number of changes that were written. The control plane sets
// countKey while somebody has switched counting on, and reads the days in fusion:usage:<connection>.
const (
	countKey  = "fusion:usage:on"
	countKept = 40 * 24 * time.Hour
)

type counting struct {
	on     bool
	looked time.Time
	aside  int64 // changes that became letters since the last acknowledgement
}

// acknowledge ends the messages. While counting is on, their changes are counted in the same transaction, so a
// batch that comes twice counts once. While it is off, this costs one question a minute.
func (d *delivery) acknowledge(ctx context.Context, ids []string, changes int64) error {
	c := &d.counts
	if time.Since(c.looked) > d.w.lookAgain() {
		n, err := d.w.Redis.Exists(ctx, countKey).Result()
		if err == nil { // else as before
			c.on, c.looked = n > 0, time.Now()
		}
	}
	changes -= c.aside
	c.aside = 0
	if !c.on || changes <= 0 {
		return d.w.Redis.XAck(ctx, d.key(), group, ids...).Err()
	}
	_, err := d.w.Redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		key := "fusion:usage:" + d.conn
		p.XAck(ctx, d.key(), group, ids...)
		p.HIncrBy(ctx, key, time.Now().UTC().Format(time.DateOnly), changes)
		p.Expire(ctx, key, countKept)
		return nil
	})
	return err
}
