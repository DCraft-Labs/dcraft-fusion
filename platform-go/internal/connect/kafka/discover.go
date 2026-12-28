package kafka

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

const (
	sampleSize = 200 // messages per topic, from its start and again from its end
	mostTopics = 300 // that are offered at once
)

// details returns the partitions of topics that must exist.
func (s *source) details(ctx context.Context, names []string) (kadm.TopicDetails, error) {
	all, err := s.adm.ListTopicsWithInternal(ctx, names...)
	if err != nil {
		return nil, explain("list the topics", err)
	}
	for _, name := range names {
		t, ok := all[name]
		if !ok {
			return nil, connect.Fatal(fmt.Errorf("the topic %s does not exist, or this user may not see it (right Describe)", name))
		}
		if t.Err != nil {
			return nil, explain("read the topic "+name, t.Err)
		}
	}
	return all, nil
}

type marks map[string]map[int32]int64

func collect(list kadm.ListedOffsets) (marks, error) {
	out := marks{}
	var failed error
	list.Each(func(o kadm.ListedOffset) {
		if o.Err != nil {
			failed = explain(fmt.Sprintf("find the offsets of %s, partition %d", o.Topic, o.Partition), o.Err)
		}
		if out[o.Topic] == nil {
			out[o.Topic] = map[int32]int64{}
		}
		out[o.Topic][o.Partition] = o.Offset
	})
	return out, failed
}

// ends returns the ends up to which transactions are decided.
func (s *source) ends(ctx context.Context, names []string) (marks, error) {
	list, err := s.adm.ListCommittedOffsets(ctx, names...)
	if err != nil {
		return nil, explain("find the end of the topics", err)
	}
	return collect(list)
}

func (s *source) bounds(ctx context.Context, names []string) (starts, ends marks, err error) {
	if len(names) == 0 {
		return marks{}, marks{}, nil // no names would mean all topics
	}
	list, err := s.adm.ListStartOffsets(ctx, names...)
	if err != nil {
		return nil, nil, explain("find the start of the topics", err)
	}
	if starts, err = collect(list); err != nil {
		return nil, nil, err
	}
	ends, err = s.ends(ctx, names)
	return starts, ends, err
}

// offered lists the topics a person can choose.
func (s *source) offered(ctx context.Context) ([]string, error) {
	all, err := s.adm.ListTopics(ctx)
	if err != nil {
		return nil, explain("list the topics", err)
	}
	var names []string
	for name, t := range all {
		if t.IsInternal || strings.HasPrefix(name, "__") || name == "_schemas" {
			continue
		}
		if len(s.o.topics) > 0 && !slices.ContainsFunc(s.o.topics, func(p *regexp.Regexp) bool { return p.MatchString(name) }) {
			continue
		}
		if t.Err != nil {
			return nil, explain("read the topic "+name, t.Err)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	for _, want := range s.o.exact {
		if !slices.Contains(names, want) {
			// Asking for it by name tells a missing right from a missing topic.
			if _, err := s.details(ctx, []string{want}); err != nil {
				return nil, err
			}
			names = append(names, want)
		}
	}
	if len(names) == 0 {
		return nil, connect.Fatal(errors.New("no topic was found. Check the topic names, and that this user has the right Describe on them"))
	}
	if len(names) > mostTopics {
		return nil, connect.Fatal(fmt.Errorf("%d topics match, but at most %d can be offered. Enter topic names such as orders.*", len(names), mostTopics))
	}
	return names, nil
}

func (s *source) Check(ctx context.Context) error {
	if err := s.cl.Ping(ctx); err != nil {
		return explain("reach the brokers", err)
	}
	names, err := s.offered(ctx)
	if err != nil {
		return err
	}
	_, ends, err := s.bounds(ctx, names)
	if err != nil {
		return err
	}
	if err := s.mayRead(ctx, names, ends); err != nil {
		return err
	}
	if err := s.registry.check(ctx); err != nil {
		return err
	}
	if s.o.group == "" {
		return nil
	}
	groups, err := s.adm.DescribeGroups(ctx, s.o.group)
	if err == nil {
		err = groups[s.o.group].Err
	}
	if err != nil {
		return explain("use the consumer group "+s.o.group, err)
	}
	if len(groups[s.o.group].Members) > 0 {
		return connect.Fatal(fmt.Errorf("the consumer group %s is in use by another program. Choose a name of its own, so that its offsets are not changed", s.o.group))
	}
	return nil
}

// mayRead tries to fetch. A missing right Read shows only then, also for an empty partition.
func (s *source) mayRead(ctx context.Context, names []string, ends marks) error {
	at := map[string]map[int32]kgo.Offset{}
	for _, name := range names {
		for p, end := range ends[name] {
			at[name] = map[int32]kgo.Offset{p: kgo.NewOffset().At(end)}
			break
		}
	}
	cl, err := s.consumer(at)
	if err != nil {
		return err
	}
	defer cl.Close()
	short, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for short.Err() == nil {
		var failed error
		cl.PollFetches(short).EachError(func(topic string, _ int32, err error) {
			if topic != "" && failed == nil {
				failed = explain("read the topic "+topic, err)
			}
		})
		if failed != nil {
			return failed
		}
	}
	return ctx.Err()
}

// sample reads some of the oldest and newest messages of topics, without moving any position.
func (s *source) sample(ctx context.Context, names []string) (map[string][]*kgo.Record, error) {
	starts, ends, err := s.bounds(ctx, names)
	if err != nil {
		return nil, err
	}
	head, tail := map[string]map[int32][2]int64{}, map[string]map[int32][2]int64{}
	for _, name := range names {
		head[name], tail[name] = map[int32][2]int64{}, map[int32][2]int64{}
		each := int64(max(sampleSize/max(len(starts[name]), 1), 5))
		for p, start := range starts[name] {
			end := ends[name][p]
			if start < end {
				head[name][p] = [2]int64{start, min(start+each, end)}
			}
			if from := max(start+each, end-each); from < end {
				tail[name][p] = [2]int64{from, end}
			}
		}
	}
	out := map[string][]*kgo.Record{}
	for _, part := range []map[string]map[int32][2]int64{head, tail} {
		if err := s.peek(ctx, part, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// peek reads the given ranges. Ranges without messages, such as compacted ones, end it after a pause.
func (s *source) peek(ctx context.Context, want map[string]map[int32][2]int64, out map[string][]*kgo.Record) error {
	at, open := map[string]map[int32]kgo.Offset{}, 0
	for name, parts := range want {
		for p, r := range parts {
			if at[name] == nil {
				at[name] = map[int32]kgo.Offset{}
			}
			at[name][p] = kgo.NewOffset().At(r[0])
			open++
		}
	}
	if open == 0 {
		return nil
	}
	cl, err := s.consumer(at)
	if err != nil {
		return err
	}
	defer cl.Close()
	quiet := time.Now()
	for open > 0 && time.Since(quiet) < 4*time.Second {
		short, cancel := context.WithTimeout(ctx, time.Second)
		got := cl.PollRecords(short, 2000)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var failed error
		got.EachError(func(topic string, _ int32, err error) {
			if topic != "" && failed == nil {
				failed = explain("read the topic "+topic, err)
			}
		})
		if failed != nil {
			return failed
		}
		got.EachRecord(func(rec *kgo.Record) {
			r, ok := want[rec.Topic][rec.Partition]
			if !ok {
				return
			}
			quiet = time.Now()
			if rec.Offset < r[1] && !rec.Attrs.IsControl() {
				out[rec.Topic] = append(out[rec.Topic], rec)
			}
			if rec.Offset+1 >= r[1] {
				delete(want[rec.Topic], rec.Partition)
				cl.PauseFetchPartitions(map[string][]int32{rec.Topic: {rec.Partition}})
				open--
			}
		})
	}
	return nil
}

// lay decides the layout of a topic and guesses its columns from messages.
func (s *source) lay(ctx context.Context, name string, recs []*kgo.Record) (*layout, error) {
	var first []*message
	for _, rec := range recs {
		if s.o.leaveOut[place(rec)] {
			continue
		}
		m, err := s.read(ctx, rec)
		if err != nil {
			return nil, err
		}
		first = append(first, m)
	}
	return shapeOf(s.o, name, first)
}

// shapeOf is lay for messages that are decoded already.
func shapeOf(o *options, name string, first []*message) (*layout, error) {
	l := &layout{}
	if err := l.decide(o, name, first); err != nil {
		return nil, err
	}
	if l.Mode == byOffset {
		l.learn(l.offsetColumns())
	}
	var g shape.Guess
	for _, m := range first {
		if object, ok := m.val.object(); ok && m.hasVal && (m.val.n == nil || len(m.val.n.fields) == 0) {
			names := make([]string, 0, len(object))
			for k := range object {
				if _, seen := g.Seen(k); !seen {
					names = shape.Fields(m.val.raw, m.val.at...)
					break
				}
				names = append(names, k)
			}
			g.Add(object, names)
		}
	}
	guessed := shape.NewColumns(g.Columns())
	for _, m := range first {
		// Key columns come first. The types of keys are never guessed from the values.
		if object, ok := m.key.object(); ok && l.Mode == byMessageKey && object != nil {
			l.learn(onlyKeys(m.key.columns(), l.Keys))
		} else if l.Mode == byFields {
			for _, k := range l.Keys {
				if c, ok := guessed.Find(k); ok {
					l.learn([]connect.Column{c})
				}
			}
		}
	}
	l.learn(guessed.List)
	// Deleted rows last: the others may show that the message key holds the key field.
	for _, deleted := range []bool{false, true} {
		for _, m := range first {
			if m.op == "t" || (!m.hasVal || m.op == "d") != deleted {
				continue
			}
			if _, _, err := l.change(m); err != nil {
				return nil, err
			}
		}
	}
	return l, nil
}

func (s *source) Discover(ctx context.Context) ([]connect.Table, error) {
	names, err := s.offered(ctx)
	if err != nil {
		return nil, err
	}
	starts, ends, err := s.bounds(ctx, names)
	if err != nil {
		return nil, err
	}
	samples, err := s.sample(ctx, names)
	if err != nil {
		return nil, err
	}
	var out []connect.Table
	for _, name := range names {
		if len(samples[name]) == 0 && !s.o.perMessage && len(s.o.keyFields[name]) == 0 {
			continue // its key is not known before its first message, see "needs" in the console
		}
		l, err := s.lay(ctx, name, samples[name])
		if err != nil {
			return nil, err
		}
		l.learnKeys()
		var rows int64
		for p, end := range ends[name] {
			rows += end - starts[name][p]
		}
		out = append(out, connect.Table{Schema: tableSchema, Name: name, Columns: l.Columns, Keys: l.Keys, Rows: &rows})
	}
	if len(out) == 0 {
		return nil, connect.Fatal(errors.New("the topics that match hold no messages yet. Enter key fields for them, or choose one row per message"))
	}
	return out, nil
}

// learnKeys adds the key columns that no message has shown yet, as text.
func (l *layout) learnKeys() {
	for _, k := range l.Keys {
		if _, ok := l.columns().Find(k); !ok {
			l.learn([]connect.Column{{Name: k, Type: connect.String}})
		}
	}
}
