package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

const (
	fewest     = 8        // messages that are asked for at once,
	atMost     = 128      // more when many are waiting
	batchBytes = 16 << 20 // no more is added to a batch that has this much
)

// Wholesale is a destination that is faster with larger batches. Rows tells how many it wants, when so many are waiting.
type Wholesale interface {
	Rows(usual int) int
}

type entry struct {
	id  string
	raw string
	msg contract.Message
	err error // the message cannot be used
	// lost: Redis still says that nobody finished this message, but it is gone.
	lost  bool
	again bool // a letter that is sent again
}

// take reads the next messages. No other message may be unfinished.
func (d *delivery) take(ctx context.Context, from *string) ([]entry, error) {
	finished := make(chan struct{})
	close(finished)
	batch, err := d.read(ctx, from, finished)
	if err != nil {
		return nil, err
	}
	return d.complete(ctx, from, batch)
}

// complete makes sure that nothing older than the batch is left out: Redis may have given a message to a
// connection that is gone, of the writer that was killed or of an answer that got lost. Newer changes of the
// same rows must not be written before it. All earlier messages must be finished when it is called.
func (d *delivery) complete(ctx context.Context, from *string, batch []entry) ([]entry, error) {
	if *from != ">" {
		return batch, nil
	}
	open, err := d.w.Redis.XPending(ctx, d.key(), group).Result()
	if err != nil {
		return nil, fmt.Errorf("Redis: %w", err)
	}
	if n := open.Consumers[consumer]; n != int64(len(batch)) {
		d.log.Info("messages that nobody finished are read again", "messages", n, "read", len(batch))
		*from = "0"
		return nil, nil
	}
	return batch, nil
}

// meanwhile reads the next batch while write brings the one before to the destination. Nothing of the next batch
// is used before write has ended well. When it fails, the next run reads both again.
func (d *delivery) meanwhile(ctx context.Context, from *string, write func() error) ([]entry, error) {
	if *from != ">" { // what an earlier run did not finish is read step by step
		return nil, write()
	}
	reading, stop := context.WithCancel(ctx)
	defer stop()
	var next []entry
	var failed error
	written, read := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(read)
		next, failed = d.read(reading, from, written)
	}()
	err := write()
	close(written)
	if err != nil {
		stop()
	}
	<-read
	if err != nil {
		return nil, err
	}
	if failed != nil {
		return nil, failed
	}
	return d.complete(ctx, from, next)
}

// read collects messages until there are enough rows or enough time has passed. While the batch before is still
// being written there is always time.
func (d *delivery) read(ctx context.Context, from *string, written <-chan struct{}) (batch []entry, err error) {
	until, rows, bytes, count := time.Now().Add(d.w.Wait), 0, 0, fewest
	late := func() bool {
		select {
		case <-written:
			return time.Now().After(until)
		default:
			return false
		}
	}
	most := d.w.Batch
	if w, ok := d.dest.(Wholesale); ok {
		most = w.Rows(most)
	}
	for rows < most && bytes < batchBytes {
		res, err := d.w.Redis.XReadGroup(ctx, &redis.XReadGroupArgs{Group: group, Consumer: consumer,
			Streams: []string{d.key(), *from}, Count: int64(count), Block: min(500*time.Millisecond, max(d.w.Wait, time.Millisecond))}).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, fmt.Errorf("Redis: %w", err)
		}
		had := len(batch)
		for _, s := range res {
			for _, m := range s.Messages {
				if *from != ">" {
					*from = m.ID
				}
				raw, _ := m.Values["task"].(string)
				batch, bytes = append(batch, entry{id: m.ID, lost: len(m.Values) == 0, raw: raw}), bytes+len(raw)
			}
		}
		fresh := batch[had:]
		spread.Each(len(fresh), 1, func(i int) { fresh[i].decode() })
		for i := range fresh {
			rows += len(fresh[i].msg.Events)
		}
		if len(fresh) == 0 {
			if *from != ">" {
				*from = ">"
				continue
			}
			select {
			case <-written:
				if len(batch) > 0 || late() {
					return batch, nil
				}
			default:
			}
		}
		if late() {
			break
		}
		if len(fresh) == count { // more are waiting: ask for as many as are missing, if they are like the ones before
			count = min(2*count, atMost, (most-rows)*len(batch)/max(rows, 1)+1, (batchBytes-bytes)*len(batch)/max(bytes, 1)+1)
			count = max(count, fewest)
		}
	}
	return batch, nil
}

func (e *entry) decode() {
	if e.lost {
		return
	}
	e.err = json.Unmarshal([]byte(e.raw), &e.msg)
	if e.err == nil && e.msg.Format != 2 {
		e.err = errors.New("it is not in event format 2; set CDC_EVENT_FORMAT=2 for the capture worker")
	}
}
