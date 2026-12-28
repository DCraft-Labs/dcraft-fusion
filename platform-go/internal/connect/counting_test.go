package connect

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Needs CONNECT_TEST_REDIS.
func TestCounting(t *testing.T) {
	opts, err := redis.ParseURL(os.Getenv("CONNECT_TEST_REDIS"))
	if err != nil {
		t.Skip("CONNECT_TEST_REDIS is not set")
	}
	ctx, r := context.Background(), redis.NewClient(opts)
	defer r.Close()
	calls := &askedRedis{}
	r.AddHook(calls)
	d := &delivery{w: &Writer{Redis: r}, conn: "counting-test"}
	day := "fusion:usage:" + d.conn
	clean := func() { r.Del(ctx, countKey, day, d.key()) }
	clean()
	defer clean()
	if err := r.XGroupCreateMkStream(ctx, d.key(), group, "0").Err(); err != nil {
		t.Fatal(err)
	}
	batch := func(changes int64) {
		t.Helper()
		id, err := r.XAdd(ctx, &redis.XAddArgs{Stream: d.key(), Values: []any{"task", "{}"}}).Result()
		if err != nil {
			t.Fatal(err)
		}
		if err := r.XReadGroup(ctx, &redis.XReadGroupArgs{Group: group, Consumer: "x", Streams: []string{d.key(), ">"}}).Err(); err != nil {
			t.Fatal(err)
		}
		calls.n = 0
		if err := d.acknowledge(ctx, []string{id}, changes); err != nil {
			t.Fatal(err)
		}
		if left := r.XPending(ctx, d.key(), group).Val(); left.Count != 0 {
			t.Fatal("the message was not acknowledged")
		}
	}
	batch(5)
	batch(5)
	if n := calls.n; n != 2 { // the acknowledgement and XPending
		t.Fatalf("a batch needs %d calls while counting is off", n)
	}
	if n := r.Exists(ctx, day).Val(); n != 0 {
		t.Fatal("changes were counted while counting is off")
	}
	r.Set(ctx, countKey, "1", time.Minute)
	d.counts.looked = time.Time{} // a minute later
	batch(5)
	d.counts.aside = 2
	batch(7)
	batch(0)
	if n, err := r.HGet(ctx, day, time.Now().UTC().Format(time.DateOnly)).Int(); err != nil || n != 10 {
		t.Fatalf("%d changes were counted, %v", n, err)
	}
	if left := r.TTL(ctx, day).Val(); left < 39*24*time.Hour {
		t.Fatalf("the count goes away after %v", left)
	}
}

type askedRedis struct{ n int }

func (c *askedRedis) DialHook(next redis.DialHook) redis.DialHook { return next }
func (c *askedRedis) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error { c.n++; return next(ctx, cmd) }
}
func (c *askedRedis) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error { c.n++; return errors.Join(next(ctx, cmds)) }
}
