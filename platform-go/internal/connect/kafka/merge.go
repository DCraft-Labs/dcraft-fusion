package kafka

import (
	"container/heap"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// lane holds what was fetched from one partition and not yet sent on.
type lane struct {
	queue []*kgo.Record
	bytes int
	done  int64 // every message before this offset was sent on
	epoch int32 // leader epoch of the last one, to notice a log that was cut
	next  int64 // every message before this offset was fetched
	end   int64 // the end of the partition when it was last asked
	empty time.Time
	// reached is an end up to which there is nothing more to fetch, although no message said so.
	reached int64
}

// stall is how long a partition may promise messages without giving any. Compaction and aborted
// transactions leave such gaps at the end of a log.
const stall = 5 * time.Second

func (l *lane) add(r *kgo.Record) {
	if r.Offset < l.next {
		return // fetched twice, after a pause
	}
	l.queue = append(l.queue, r)
	l.bytes += size(r)
	l.next = r.Offset + 1
	l.empty = time.Time{}
}

func size(r *kgo.Record) int { return len(r.Key) + len(r.Value) + 200 }

// waiting tells whether older messages may still arrive from this partition.
func (l *lane) waiting(now time.Time) bool {
	if len(l.queue) > 0 || max(l.next, l.reached) >= l.end {
		l.empty = time.Time{}
		return false
	}
	if l.empty.IsZero() {
		l.empty = now
	}
	if now.Sub(l.empty) >= stall {
		l.reached, l.empty = l.end, time.Time{}
		return false
	}
	return true
}

// passed is the offset before which nothing is left to send.
func (l *lane) passed() int64 {
	if len(l.queue) == 0 {
		return max(l.done, l.reached)
	}
	return l.done
}

func (l *lane) pop() *kgo.Record {
	r := l.queue[0]
	l.queue[0] = nil
	l.queue = l.queue[1:]
	l.bytes -= size(r)
	return r
}

type byTime []*lane

func (h byTime) Len() int { return len(h) }
func (h byTime) Less(i, j int) bool {
	return h[i].queue[0].Timestamp.Before(h[j].queue[0].Timestamp)
}
func (h byTime) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *byTime) Push(x any)   { *h = append(*h, x.(*lane)) }
func (h *byTime) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// merge returns up to limit messages in the order of their time. It stops when a partition may
// still hold an older one. The ends of the partitions must have been asked after the messages
// were fetched: then a key that moved to another partition keeps its order. now is a clock that
// only runs while messages are fetched, so a slow destination does not look like an empty partition.
func merge(lanes map[int32]*lane, limit int, now time.Time) (out []*kgo.Record) {
	h, waiting := make(byTime, 0, len(lanes)), false
	for _, l := range lanes { // all of them, because this also starts their clocks
		waiting = l.waiting(now) || waiting
		if len(l.queue) > 0 {
			h = append(h, l)
		}
	}
	if waiting && len(lanes) > 1 {
		return nil
	}
	heap.Init(&h)
	for len(h) > 0 && len(out) < limit {
		l := h[0]
		r := l.pop()
		out = append(out, r)
		if len(l.queue) > 0 {
			heap.Fix(&h, 0)
			continue
		}
		heap.Pop(&h)
		if len(lanes) > 1 && l.waiting(now) {
			break
		}
	}
	return out
}
