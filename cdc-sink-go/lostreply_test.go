package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// deafConn loses the first answer that carries a message: Redis has handed it over, and the connection breaks.
type deafConn struct {
	net.Conn
	done *atomic.Bool
}

func (c deafConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err == nil && bytes.Contains(b[:n], []byte("first-message")) && c.done.CompareAndSwap(false, true) {
		_ = c.Conn.Close()
		return 0, io.EOF
	}
	return n, err
}

// A message whose answer got lost must come before every newer one, or an old change overwrites a new one later.
func TestAnAnswerOfRedisGetsLost(t *testing.T) {
	at := os.Getenv("LAKE_TEST_REDIS")
	if at == "" {
		t.Skip("LAKE_TEST_REDIS is not set")
	}
	opt, err := redis.ParseURL(at)
	if err != nil {
		t.Fatal(err)
	}
	direct, lost := redis.NewClient(opt), &atomic.Bool{}
	broken := *opt
	broken.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return deafConn{c, lost}, err
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	cfg := Config{StreamPrefix: "test:lost:", Group: "g", BatchEvents: 1, MaxWait: 100 * time.Millisecond}
	conn := fmt.Sprintf("c%d", time.Now().UnixNano())
	defer direct.Del(context.Background(), cfg.StreamPrefix+conn)
	s := newStream(ctx, redis.NewClient(&broken), cfg, nil, "sink-1", conn)
	s.checked = time.Now()

	var want, got []string
	for _, raw := range []string{"first-message", "second", "third"} {
		id, err := direct.XAdd(ctx, &redis.XAddArgs{Stream: s.key, Values: []any{"task", raw}}).Result()
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, id)
		for range 3 { // each message alone, so that the lost one is not in the same answer as the next
			for _, b := range s.read(ctx, cfg) {
				for _, id := range b.IDs {
					got = append(got, id)
					direct.XAck(ctx, s.key, s.group, id)
				}
			}
		}
	}
	if !lost.Load() {
		t.Fatal("no answer was lost")
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("read %v, want %v", got, want)
	}
}
