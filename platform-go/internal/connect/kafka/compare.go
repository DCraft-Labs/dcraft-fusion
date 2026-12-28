package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

// Traits: a key comes once for every message that is still in the topic.
func (s *source) Traits(ctx context.Context, w connect.Wanted) (connect.Traits, error) {
	if s.o.fromEnd {
		return connect.Traits{}, connect.Fatal(errors.New("this source reads only messages that arrived after it was added, so its copy was never meant to hold the whole topic"))
	}
	if _, err := s.details(ctx, []string{w.Name}); err != nil {
		return connect.Traits{}, err
	}
	starts, _, err := s.bounds(ctx, []string{w.Name})
	if err != nil {
		return connect.Traits{}, err
	}
	cut := false
	for _, at := range starts[w.Name] {
		cut = cut || at > 0
	}
	policy := ""
	if list, err := s.adm.DescribeTopicConfigs(ctx, w.Name); err == nil {
		for _, c := range list {
			for _, one := range c.Configs {
				if one.Key == "cleanup.policy" && one.Value != nil {
					policy = *one.Value
				}
			}
		}
	}
	t := connect.Traits{Repeats: !slices.Contains(w.Keys, colOffset)}
	switch {
	case !t.Repeats && strings.Contains(policy, "compact"):
		t.Forgets = "the topic is compacted, so Kafka removes older messages that the copy keeps, one row for each"
	case cut && policy == "":
		t.Forgets = "Kafka has removed the oldest messages, and the user may not read the topic's setting cleanup.policy"
	case cut && strings.Contains(policy, "delete"):
		t.Forgets = "the topic deletes old messages, and the copy keeps their rows"
	}
	return t, nil
}

// ending is where the partitions of a topic ended.
type ending struct {
	s     *source
	topic string
	ends  map[int32]int64
	stuck map[int32]int64 // where the reader was at the last look
}

func (s *source) Mark(ctx context.Context, w connect.Wanted) (connect.Mark, error) {
	ends, err := s.ends(ctx, []string{w.Name})
	if err != nil {
		return nil, err
	}
	return &ending{s: s, topic: w.Name, ends: ends[w.Name]}, nil
}

func (e *ending) String() string { return fmt.Sprint(e.ends) }

func (e *ending) Passed(ctx context.Context, raw json.RawMessage, _ contract.Pos) (bool, error) {
	var st state
	if len(raw) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return false, errors.New("the place of the reader cannot be read")
	}
	t := st.Topics[e.topic]
	if t == nil {
		return false, nil
	}
	open, still := map[int32]int64{}, true
	for p, end := range e.ends {
		at := t.Parts[p].Next
		if at >= end {
			continue
		}
		open[p] = at
		still = still && e.stuck != nil && e.stuck[p] == at
	}
	e.stuck = open
	if len(open) == 0 || !still {
		return len(open) == 0, nil
	}
	return e.gap(ctx, open)
}

// gap tells whether nothing is left between the place of the reader and the end. Compaction and
// aborted transactions leave such holes, and the reader never gets to the number of the end.
func (e *ending) gap(ctx context.Context, open map[int32]int64) (bool, error) {
	from := map[int32]kgo.Offset{}
	for p, at := range open {
		from[p] = kgo.NewOffset().At(at)
	}
	cl, err := e.s.consumer(map[string]map[int32]kgo.Offset{e.topic: from})
	if err != nil {
		return false, err
	}
	defer cl.Close()
	short, cancel := context.WithTimeout(ctx, stall+time.Second)
	defer cancel()
	for short.Err() == nil {
		left := false
		got := cl.PollRecords(short, 100)
		got.EachRecord(func(r *kgo.Record) { left = left || r.Offset < e.ends[r.Partition] })
		if left {
			return false, nil
		}
		for _, f := range got.Errors() {
			if !errors.Is(f.Err, context.DeadlineExceeded) {
				return false, explain("read the end of "+e.topic, f.Err)
			}
		}
	}
	return ctx.Err() == nil, ctx.Err()
}
