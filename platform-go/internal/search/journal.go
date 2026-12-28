package search

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"dcraft/platform/internal/cp"
)

// Entry is one line of the log of questions. Only the control plane shows it, to people who may
// see the settings; the caller never learns how many hits were held back.
type Entry struct {
	ID         string    `json:"event_id"` // sent again after a lost answer, it is stored once
	Collection string    `json:"collection_id"`
	At         time.Time `json:"asked_at"`
	Who        string    `json:"who"`
	OnBehalfOf string    `json:"on_behalf_of"`
	Outcome    string    `json:"outcome"` // answered, refused, failed
	Hits       int       `json:"hits"`
	Held       int       `json:"held_back"`
	Hidden     int       `json:"hidden_values"` // personal values that a rule took out of the answer
	Words      bool      `json:"words"`
	Millis     int64     `json:"ms"`
	Question   string    `json:"question,omitempty"` // only when that is switched on
}

const (
	journalMost  = 10_000
	journalBatch = 500
)

// Journal sends the log to the control plane. Questions are refused while it is full: nobody
// searches without a trace.
type Journal struct {
	CP   *cp.Client
	Bank *string

	mu   sync.Mutex
	list []Entry
}

func (j *Journal) Full() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.list) >= journalMost
}

func (j *Journal) Add(e Entry) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.list = append(j.list, e)
}

// Run sends what has come together until ctx ends, and then the rest.
func (j *Journal) Run(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			last, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer stop()
			j.flush(last)
			return
		case <-time.After(every):
			j.flush(ctx)
		}
	}
}

func (j *Journal) flush(ctx context.Context) {
	for {
		j.mu.Lock()
		part := j.list[:min(len(j.list), journalBatch)]
		j.mu.Unlock()
		if len(part) == 0 {
			return
		}
		if _, err := j.CP.Do(ctx, http.MethodPost, "/search/queries", nil, map[string]any{"bank_id": j.Bank, "queries": part}, nil); err != nil {
			slog.Error("the log of questions could not be sent, and is kept", "err", err)
			return
		}
		j.mu.Lock()
		j.list = append([]Entry(nil), j.list[len(part):]...)
		j.mu.Unlock()
	}
}

// limiter counts questions per caller and collection in the current minute, in this instance.
type limiter struct {
	mu     sync.Mutex
	minute int64
	count  map[string]int
}

func (l *limiter) allow(key string, most int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now := time.Now().Unix() / 60; now != l.minute || l.count == nil {
		l.minute, l.count = now, map[string]int{}
	}
	if l.count[key] >= most {
		return false
	}
	l.count[key]++
	return true
}
