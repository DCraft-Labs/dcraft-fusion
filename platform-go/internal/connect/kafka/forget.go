package kafka

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
)

const silence = 20 * time.Second // of a broker that has nothing more to send

// Forgetter finds the messages about a person in topics, and marks them as deleted where Kafka compacts a topic.
// Kafka has no way to remove one message at once.
type Forgetter struct{ s *source }

// Keeping is how long a topic keeps its messages.
type Keeping struct {
	Compacted bool
	For       time.Duration // 0: no limit in time
	Segment   time.Duration // Kafka removes whole files, and closes one after this time
	BySize    bool          // it also, or only, removes messages when the topic gets too large
}

// Found is what a topic holds of a person.
type Found struct {
	Messages int64     // with a value, or whose key names the person
	Newest   time.Time // of these
	Unread   int64     // messages that could not be decoded, so nobody can say who they are about
	why      error     // of the first of them
	open     []spot    // keys whose newest message is about the person and not yet marked as deleted
}

type spot struct {
	partition int32
	key       string
}

func (f *Found) Why() string {
	if f.why == nil {
		return ""
	}
	return f.why.Error()
}

func (f *Found) Open() int { return len(f.open) }

// Where says how to recognise a person in the messages of a topic.
type Where struct {
	Topic   string
	Field   string // a path such as customer.id. Empty: the whole key or value
	InValue bool
}

func Forget(ctx context.Context, set connect.Settings) (*Forgetter, error) {
	s, err := open(ctx, set)
	if err != nil {
		return nil, err
	}
	return &Forgetter{s.(*source)}, nil
}

func (f *Forgetter) Close() error { return f.s.Close() }

// Keeping reads the settings of a topic.
func (f *Forgetter) Keeping(ctx context.Context, topic string) (*Keeping, error) {
	found, err := f.s.adm.DescribeTopicConfigs(ctx, topic)
	if err != nil {
		return nil, explain("read the settings of "+topic, err)
	}
	one, err := found.On(topic, nil)
	if err == nil {
		err = one.Err
	}
	if err != nil {
		return nil, explain("read the settings of "+topic, err)
	}
	have := map[string]string{}
	for _, c := range one.Configs {
		have[c.Key] = c.MaybeValue()
	}
	number := func(name string) (int64, error) {
		n, err := strconv.ParseInt(have[name], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("the broker does not tell %s of the topic %s", name, topic)
		}
		return n, nil
	}
	k := &Keeping{Compacted: strings.Contains(have["cleanup.policy"], "compact")}
	if !strings.Contains(have["cleanup.policy"], "delete") {
		return k, nil
	}
	kept, err := number("retention.ms")
	segment, err2 := number("segment.ms")
	size, err3 := number("retention.bytes")
	if err := errors.Join(err, err2, err3); err != nil {
		return nil, err
	}
	if kept >= 0 && kept < math.MaxInt64/int64(time.Millisecond) {
		k.For, k.Segment = max(time.Duration(kept)*time.Millisecond, time.Millisecond), time.Duration(min(segment, math.MaxInt64/int64(4*time.Millisecond)))*time.Millisecond
	}
	k.BySize = size >= 0
	return k, nil
}

// Look reads the whole topic, up to where it ends now.
func (f *Forgetter) Look(ctx context.Context, w Where, is func(v any) bool) (*Found, error) {
	starts, err := f.s.adm.ListStartOffsets(ctx, w.Topic)
	if err == nil {
		err = starts.Error()
	}
	if err != nil {
		return nil, explain("read "+w.Topic, err)
	}
	ends, err := f.s.adm.ListEndOffsets(ctx, w.Topic) // also what is in open transactions: reading would wait for them
	if err == nil {
		err = ends.Error()
	}
	if err != nil {
		return nil, explain("read "+w.Topic, err)
	}
	at, until := map[int32]kgo.Offset{}, map[int32]int64{}
	starts.Each(func(o kadm.ListedOffset) {
		if end, ok := ends.Lookup(w.Topic, o.Partition); ok && end.Offset > o.Offset {
			at[o.Partition], until[o.Partition] = kgo.NewOffset().At(o.Offset), end.Offset
		}
	})
	if len(starts[w.Topic]) == 0 {
		return nil, explain("read "+w.Topic, kerr.UnknownTopicOrPartition)
	}
	out, open := &Found{}, map[spot]bool{}
	if len(at) == 0 {
		return out, nil
	}
	cl, err := f.s.consumer(map[string]map[int32]kgo.Offset{w.Topic: at})
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	for len(until) > 0 {
		wait, cancel := context.WithTimeout(ctx, silence)
		got := cl.PollFetches(wait)
		stalled := wait.Err() != nil && ctx.Err() == nil
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if stalled {
			// The last messages of a compacted topic may be gone, so the end is never reached.
			if err := f.closed(ctx, w.Topic, until); err != nil {
				return nil, err
			}
			break
		}
		if err := got.Err(); err != nil {
			return nil, explain("read "+w.Topic, err)
		}
		got.EachRecord(func(r *kgo.Record) {
			if end, ok := until[r.Partition]; ok && r.Offset < end {
				f.take(ctx, w, r, is, out, open)
			}
			if r.Offset >= until[r.Partition]-1 {
				delete(until, r.Partition)
			}
		})
	}
	for one, yes := range open {
		if yes {
			out.open = append(out.open, one)
		}
	}
	return out, ctx.Err()
}

func (f *Forgetter) take(ctx context.Context, w Where, r *kgo.Record, is func(v any) bool, out *Found, open map[spot]bool) {
	if r.Attrs.IsControl() {
		return
	}
	at := spot{r.Partition, string(r.Key)}
	if w.InValue && r.Value == nil {
		delete(open, at)
		return
	}
	var d doc
	var err error
	if w.InValue {
		d, err = f.s.decodeValue(ctx, r.Value)
	} else if r.Key != nil {
		d, err = f.s.decodeKey(ctx, r.Key)
	}
	if err != nil {
		if out.Unread++; out.why == nil {
			out.why = err
		}
		return
	}
	mine := false
	for _, v := range inside(d.v, w) {
		mine = mine || is(v)
	}
	if !mine {
		if w.InValue {
			delete(open, at) // the newest message with this key is about somebody else; Kafka removes the older one itself
		}
		return
	}
	out.Messages++
	if r.Timestamp.After(out.Newest) {
		out.Newest = r.Timestamp
	}
	if r.Key != nil {
		open[at] = r.Value != nil
	}
}

// inside gives the values at the path. It looks through what Debezium puts around a row.
func inside(v any, w Where) (out []any) {
	if w.Field == "" {
		return []any{v}
	}
	top, ok := v.(map[string]any)
	if !ok {
		return []any{} // a tombstone or another kind of message
	}
	roots := []any{v}
	if p, ok := top["payload"].(map[string]any); ok && len(top) == 2 && top["schema"] != nil {
		top = p
		roots = append(roots, p)
	}
	roots = append(roots, top["before"], top["after"])
	for _, root := range roots {
		if t, ok := root.(string); ok { // Debezium for MongoDB
			if d, err := jsonDoc([]byte(t)); err == nil {
				root = d.v
			}
		}
		at := root
		for step := range strings.SplitSeq(w.Field, ".") {
			m, _ := at.(map[string]any)
			at = m[step]
		}
		if at != nil {
			out = append(out, at)
		}
	}
	return out
}

// Mark writes a tombstone for every key whose newest message is about the person, into the partition of that key.
func (f *Forgetter) Mark(ctx context.Context, topic string, found *Found) (int, error) {
	if len(found.open) == 0 {
		return 0, nil
	}
	cl, err := kgo.NewClient(append(f.s.o.client[:len(f.s.o.client):len(f.s.o.client)], kgo.RecordPartitioner(kgo.ManualPartitioner()), kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerBatchCompression(kgo.NoCompression()), kgo.RecordDeliveryTimeout(time.Minute))...)
	if err != nil {
		return 0, connect.Fatal(fmt.Errorf("the settings cannot be used: %w", err))
	}
	defer cl.Close()
	records := make([]*kgo.Record, len(found.open))
	for i, one := range found.open {
		records[i] = &kgo.Record{Topic: topic, Partition: one.partition, Key: bytes.Clone([]byte(one.key))}
	}
	done, failed := 0, error(nil)
	for _, r := range cl.ProduceSync(ctx, records...) {
		if r.Err == nil {
			done++
		}
		if failed == nil {
			failed = r.Err
		}
	}
	if errors.Is(failed, kerr.TopicAuthorizationFailed) {
		return done, connect.Fatal(fmt.Errorf("Kafka does not allow this user to write to %s. Give it the right Write on the topic", topic))
	}
	if failed != nil {
		return done, explain("write to "+topic, failed)
	}
	return done, nil
}

// closed tells whether the brokers answer and no open transaction hides messages before these offsets.
func (f *Forgetter) closed(ctx context.Context, topic string, until map[int32]int64) error {
	now, err := f.s.adm.ListCommittedOffsets(ctx, topic)
	if err == nil {
		err = now.Error()
	}
	if err != nil {
		return explain("read "+topic, err)
	}
	for p, end := range until {
		if at, ok := now.Lookup(topic, p); !ok || at.Offset < end {
			return fmt.Errorf("the topic %s could not be read to its end, because a transaction in partition %d is still open", topic, p)
		}
	}
	return nil
}
