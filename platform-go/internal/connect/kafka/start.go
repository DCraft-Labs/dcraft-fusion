package kafka

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
)

// begin finds where to start in every partition, and refuses to go on where messages are lost.
func (r *reader) begin(ctx context.Context) (map[string]map[int32]kgo.Offset, error) {
	loaded := map[string]bool{}
	for _, t := range r.f.Tables() {
		r.names = append(r.names, t.Name)
		loaded[t.Name] = t.Loaded
	}
	details, err := r.details(ctx, r.names)
	if err != nil {
		return nil, err
	}
	starts, ends, err := r.bounds(ctx, r.names)
	if err != nil {
		return nil, err
	}
	out := map[string]map[int32]kgo.Offset{}
	for _, name := range r.names {
		t := r.st.Topics[name]
		if t == nil {
			t = &topic{}
			r.st.Topics[name] = t
		}
		t.name, t.lanes = name, map[int32]*lane{}
		if err := t.sameTopic(details[name].ID); err != nil {
			return nil, err
		}
		if loaded[name] && t.Parts != nil {
			t.Until = nil
		} else if t.Until == nil {
			// New, or one more connection wants the topic: it needs the messages from the start.
			t.Parts, t.Until, t.Rows = map[int32]part{}, ends[name], 0
			for p, at := range starts[name] {
				if r.o.fromEnd {
					at = ends[name][p]
				}
				t.Parts[p] = part{Next: at, Epoch: -1}
			}
		}
		out[name] = map[int32]kgo.Offset{}
		for p := range details[name].Partitions {
			offset, err := t.open(p, starts[name][p], ends[name][p])
			if err != nil {
				return nil, err
			}
			out[name][p] = offset
		}
	}
	r.looked = time.Now()
	return out, r.decideAll(ctx)
}

func (t *topic) sameTopic(id kadm.TopicID) error {
	text := ""
	if id != (kadm.TopicID{}) {
		text = id.String()
	}
	if t.ID != "" && text != "" && t.ID != text {
		return connect.Lost(fmt.Errorf("the topic %s was deleted and created again. Load this source again", t.name))
	}
	if text != "" {
		t.ID = text
	}
	return nil
}

// open starts to follow a partition where it was left.
func (t *topic) open(p int32, start, end int64) (kgo.Offset, error) {
	at, known := t.Parts[p]
	if !known {
		at = part{Next: 0, Epoch: -1} // added after the first load, so its first message counts
		if start > 0 {
			return kgo.Offset{}, connect.Lost(fmt.Errorf("partition %d of %s is new, but %s", p, t.name, lostText))
		}
		t.Parts[p] = at
	}
	if at.Next < start {
		return kgo.Offset{}, connect.Lost(fmt.Errorf("partition %d of %s: %s. Missing: %d offsets", p, t.name, lostText, start-at.Next))
	}
	if at.Next > end {
		return kgo.Offset{}, connect.Lost(fmt.Errorf("partition %d of %s ends at %d, but messages up to %d were read already. "+
			"The topic was emptied or Kafka lost messages. Load this source again", p, t.name, end, at.Next))
	}
	t.lanes[p] = &lane{done: at.Next, next: at.Next, epoch: at.Epoch, end: end}
	return kgo.NewOffset().At(at.Next).WithEpoch(at.Epoch), nil
}

// decideAll looks at a few messages of every topic whose layout is not known yet.
func (r *reader) decideAll(ctx context.Context) error {
	var fresh []string
	for _, name := range r.names {
		l := &r.st.Topics[name].layout
		if l.Mode == "" {
			fresh = append(fresh, name)
		} else if !l.agrees(r.o, name) {
			return connect.Lost(fmt.Errorf("the way in which rows of %s are told apart was changed. Load this source again", name))
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	samples, err := r.sample(ctx, fresh)
	if err != nil {
		return err
	}
	for _, name := range fresh {
		if len(samples[name]) == 0 {
			continue // decided when the first message arrives
		}
		l, err := r.lay(ctx, name, samples[name])
		if err != nil {
			return err
		}
		r.st.Topics[name].layout = *l
	}
	return nil
}

// look finds partitions that were added and topics that were replaced.
func (r *reader) look(ctx context.Context) error {
	r.looked = time.Now()
	details, err := r.details(ctx, r.names)
	if err != nil {
		return err
	}
	fresh := map[string]map[int32]kgo.Offset{}
	for _, name := range r.names {
		t := r.st.Topics[name]
		if err := t.sameTopic(details[name].ID); err != nil {
			return err
		}
		if len(details[name].Partitions) <= len(t.lanes) {
			continue
		}
		starts, ends, err := r.bounds(ctx, []string{name})
		if err != nil {
			return err
		}
		for p := range details[name].Partitions {
			if t.lanes[p] != nil {
				continue
			}
			offset, err := t.open(p, starts[name][p], ends[name][p])
			if err != nil {
				return err
			}
			if fresh[name] == nil {
				fresh[name] = map[int32]kgo.Offset{}
			}
			fresh[name][p], r.dirty = offset, true
			slog.Info("a new partition is read", "topic", name, "partition", p)
		}
	}
	if len(fresh) > 0 {
		r.cl.AddConsumePartitions(fresh)
	}
	return nil
}
