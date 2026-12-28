package usage

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Needs a Redis that may be emptied: CONNECT_TEST_REDIS=redis://localhost:6379/9
func TestAdd(t *testing.T) {
	url := os.Getenv("CONNECT_TEST_REDIS")
	if url == "" {
		t.Skip("CONNECT_TEST_REDIS is not set")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	ctx, rdb := context.Background(), redis.NewClient(opts)
	defer rdb.Close()
	defer rdb.Del(ctx, "fusion:usage:usage-test")
	ist := time.FixedZone("IST", 19800)
	for _, one := range []struct {
		at   time.Time
		rows int64
	}{{time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC), 3}, {time.Date(2026, 12, 1, 5, 0, 0, 0, ist), 4}, {time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 5}, {time.Now(), 0}} {
		if _, err := rdb.Pipelined(ctx, func(p redis.Pipeliner) error { add(ctx, p, "usage-test", one.rows, one.at); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	got := rdb.HGetAll(ctx, "fusion:usage:usage-test").Val()
	if len(got) != 2 || got["2026-11-30"] != "7" || got["2026-12-01"] != "5" {
		t.Errorf("counted %v", got)
	}
	if ttl := rdb.TTL(ctx, "fusion:usage:usage-test").Val(); ttl <= 0 || ttl > kept {
		t.Errorf("kept for %v", ttl)
	}
}
