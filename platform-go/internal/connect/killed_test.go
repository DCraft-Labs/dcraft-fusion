package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
)

// mortal kills the writer at one of its commands to Redis, before or after Redis has done it.
type mortal struct {
	mu        sync.Mutex // the writer reads ahead while it writes
	calls, at int
	after     bool
	dead      bool
}

func (m *mortal) step(do func() error) error {
	m.mu.Lock()
	m.calls++
	now := m.calls == m.at
	m.dead = m.dead || now
	dead := m.dead
	m.mu.Unlock()
	if now && m.after {
		_ = do()
	}
	if dead {
		return errKilled
	}
	return do()
}

func (m *mortal) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}
func (m *mortal) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, c redis.Cmder) error {
		err := m.step(func() error { return next(ctx, c) })
		if errors.Is(err, errKilled) {
			c.SetErr(err)
		}
		return err
	}
}
func (m *mortal) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cs []redis.Cmder) error {
		return m.step(func() error { return next(ctx, cs) })
	}
}

// killedAtRedis is killedAnywhere for the commands to Redis. A batch of 1 row takes 8 messages at a time.
func killedAtRedis(t *testing.T, want string, script ...string) {
	s := newSweeper(t)
	for _, batch := range []int{1, 100} {
		for _, after := range []bool{false, true} {
			for at := 1; ; at++ {
				s.rdb.FlushDB(context.Background())
				*s.dest = marking{rows: map[string]string{}, counted: true}
				life := &mortal{at: at, after: after}
				s.w.Batch, s.w.Redis = batch, redis.NewClient(s.rdb.Options())
				s.w.Redis.AddHook(life)
				s.send(script...)
				err := s.run()
				died := life.dead
				if life.dead = false; died {
					if err == nil || errors.Is(err, context.Canceled) {
						t.Logf("batch %d, command %d: its failure was not noticed", batch, at)
					}
					s.send("live u 9 9") // so that there is something to finish
					err = s.run()
				}
				_ = s.w.Redis.Close()
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				s.see(fmt.Sprintf("batch %d, killed at command %d, after it %v", batch, at, after), want)
				if !died {
					break
				}
			}
		}
	}
}

// A change is finished, then an older loaded row for the same key comes with the end of the load.
func TestAnOldLoadedRowAtTheEnd(t *testing.T) {
	killedAtRedis(t, "t/1 t/2 u/9", "begin t 1", "live t 1 -3 2", "live u 1 9", "live u 1 9", "live u 1 9", "live u 1 9", "live u 1 9", "live u 1 9",
		"load t 1 1 2 3", "complete 1", "live u 1 9")
}

// A row that came just before the reload is gone at the source since.
func TestAnOldRowAtTheBeginning(t *testing.T) {
	killedAtRedis(t, "t/1 u/9", "begin t 1", "load t 1 1 2", "complete 1", "live t 1 5", "again t 2", "load t 2 1", "live u 2 9", "complete 2")
}

// Redis gave messages to a connection that is gone: to the writer that was killed, or in an answer
// that got lost on the way. Newer changes of the same rows must not be written before them.
func TestMessagesThatNobodyGot(t *testing.T) {
	s := newSweeper(t)
	ctx, stop := context.WithCancel(context.Background())
	over := make(chan error)
	go func() {
		over <- (&delivery{w: s.w, conn: "c", log: slog.New(slog.DiscardHandler)}).run(ctx, func() {})
	}()
	finished := func() {
		for range 500 {
			time.Sleep(10 * time.Millisecond)
			if g := s.rdb.XInfoGroups(ctx, streamPrefix()+"c").Val(); len(g) == 1 && g[0].Lag == 0 && g[0].Pending == 0 {
				return
			}
		}
		t.Fatal("a message stays unfinished: ", s.rdb.XPending(ctx, streamPrefix()+"c", group).Val())
	}
	gone := func(key string) { s.lose(key) }
	s.send("live t 1 1")
	finished()
	gone(`{"id":5}`)
	s.send("live t 1 -5 6")
	finished()
	gone(`{"id":7}`) // nothing comes after it
	finished()
	stop()
	<-over
	s.see("after messages that nobody got", "t/1 t/6 t/7")
}

// lose adds a new row of t that Redis gives to a connection which is gone.
func (s *sweeper) lose(key string) {
	ctx := context.Background()
	m := contract.Message{Format: 2, Type: contract.TypeRows, SchemaID: 7, SourceSchema: "s", SourceTable: "t", DestSchema: "D", DestTable: "t",
		PrimaryKeys: []string{"id"}, Epoch: 1, Events: []contract.Event{{Op: "INSERT", PK: json.RawMessage(key), After: json.RawMessage(key)}}}
	_, err := s.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.XAdd(ctx, &redis.XAddArgs{Stream: streamPrefix() + "c", Values: []any{"task", string(marshal(m))}})
		p.XReadGroup(ctx, &redis.XReadGroupArgs{Group: group, Consumer: consumer, Streams: []string{streamPrefix() + "c", ">"}, Block: -1})
		return nil
	})
	s.ok(err)
}

// The same while a batch is written and the next one is read already.
func TestAMessageThatNobodyGotDuringAWrite(t *testing.T) {
	s := newSweeper(t)
	s.w.Wait = 200 * time.Millisecond
	ahead := func() int64 { return s.rdb.XPending(context.Background(), streamPrefix()+"c", group).Val().Count }
	s.dest.during = func() {
		s.dest.during = nil
		s.lose(`{"id":5}`)
		s.send("live t 1 -5 6")
		for i := 0; i < 200 && ahead() < 3; i++ { // until the writer has read the newer change
			time.Sleep(5 * time.Millisecond)
		}
		if n := ahead(); n != 3 {
			t.Errorf("%d messages are given out, wanted 3", n)
		}
	}
	s.all("live t 1 1")
	s.see("the newer change is written last", "t/1 t/6")
}
