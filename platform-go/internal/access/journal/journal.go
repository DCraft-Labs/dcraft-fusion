// Package journal keeps the log of single calls: who used which tool, table or model, what was
// decided and why. No arguments, no SQL and no results, and personal data is taken out of names.
package journal

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/personal"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

const (
	maxWaiting = 50_000 // while the control plane is away
	batchSize  = 1000
	maxTables  = 100 // per call
)

// Call is one entry.
type Call struct {
	ID         string    `json:"event_id"`
	At         time.Time `json:"at"`
	Subject    string    `json:"subject"`
	OnBehalfOf string    `json:"on_behalf_of,omitempty"`
	Action     string    `json:"action"` // query | tool | model | search
	Engine     string    `json:"engine"`
	Target     string    `json:"target"` // the tool, model or collection; empty for a query
	Tables     []string  `json:"tables"`
	Decision   string    `json:"decision"` // allow | mask | filter | deny | lost
	Reason     string    `json:"reason,omitempty"`
	Policy     string    `json:"policy,omitempty"`
	Hidden     int       `json:"hidden"` // personal values taken out
}

// Sender is the part of the control plane client that is needed here.
type Sender interface {
	Do(ctx context.Context, method, path string, header http.Header, in, out any) (int, error)
}

// Journal sends calls in the background. It never makes a call wait. The zero value drops
// everything until Run is called; a nil Journal may be used too.
type Journal struct {
	Engine *policy.Engine
	CP     Sender
	BankID *string

	mu      sync.Mutex
	running bool
	waiting []Call
	lost    int
}

// Answer fills an entry from a decision about callers. A chain of agents is named by its first.
func Answer(s *policy.State, callers []access.Caller, a contract.Answer) Call {
	c := Call{Decision: a.Decision, Reason: a.Reason, Policy: a.Policy, Subject: "unknown:"}
	if len(callers) > 0 && s != nil {
		c.Subject = s.Resolve(callers[0].Who).Key
		if callers[0].OnBehalfOf != "" {
			c.OnBehalfOf = s.Resolve(callers[0].OnBehalfOf).Key
		}
	}
	if c.Reason == "" && len(a.Watched) > 0 {
		c.Reason, c.Policy = "only watched, would be "+a.Watched[0].Decision+": "+a.Watched[0].Reason, a.Watched[0].Policy
	}
	return c
}

// On tells whether calls are kept at all, for callers that would have to work for an entry.
func (j *Journal) On() bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.running && wanted(j.Engine)
}

// Add notes one call.
func (j *Journal) Add(c Call) {
	if j == nil {
		return
	}
	c.At = time.Now().UTC()
	j.mu.Lock()
	defer j.mu.Unlock()
	switch {
	case !j.running:
	case len(j.waiting) >= maxWaiting:
		j.lost++
	default:
		j.waiting = append(j.waiting, c)
	}
}

// Run sends every interval until ctx ends, then once more.
func (j *Journal) Run(ctx context.Context, interval time.Duration) {
	j.mu.Lock()
	j.running = true
	j.mu.Unlock()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			j.flush(last)
			j.mu.Lock()
			defer j.mu.Unlock()
			j.running = false
			if n := len(j.waiting) + j.lost; n > 0 {
				slog.Error("calls missing from the access log: the control plane did not take them before the end", "calls", n)
			}
			return
		case <-t.C:
			j.flush(ctx)
		}
	}
}

func (j *Journal) flush(ctx context.Context) {
	if !wanted(j.Engine) {
		j.mu.Lock()
		j.waiting, j.lost = nil, 0
		j.mu.Unlock()
		return
	}
	for {
		j.mu.Lock()
		if j.lost > 0 && len(j.waiting) < maxWaiting {
			slog.Error("calls missing from the access log", "calls", j.lost)
			j.waiting = append(j.waiting, Call{At: time.Now().UTC(), Subject: "service:policyd", Action: "tool", Decision: "lost",
				Reason: fmt.Sprintf("%d calls could not be logged", j.lost)})
			j.lost = 0
		}
		batch := j.waiting[:min(len(j.waiting), batchSize)]
		j.mu.Unlock()
		if len(batch) == 0 {
			return
		}
		// Only this goroutine removes or changes entries, so the batch may be read without the lock.
		for i := range batch {
			tidy(&batch[i])
		}
		code, err := j.CP.Do(ctx, http.MethodPost, "/access/log", nil, map[string]any{"bank_id": j.BankID, "calls": batch}, nil)
		refused := err != nil && (code == http.StatusBadRequest || code == http.StatusUnprocessableEntity)
		if err != nil && !refused {
			slog.Error("the access log could not be sent, trying again", "calls", len(batch), "err", err)
			return
		}
		j.mu.Lock()
		if refused { // sending it again would stop all later ones
			slog.Error("the control plane refused entries of the access log", "calls", len(batch), "err", err)
			j.lost += len(batch)
		}
		j.waiting = slices.Clone(j.waiting[len(batch):])
		j.mu.Unlock()
		if refused {
			return
		}
	}
}

// wanted: the log belongs to access control and to data residency.
func wanted(e *policy.Engine) bool {
	if e == nil {
		return true
	}
	s := e.State()
	if s == nil {
		return true // refusing everybody: exactly what a log is for
	}
	_, one := s.Options[contract.ModuleAccess]
	_, two := s.Options[contract.ModuleResidency]
	return one || two
}

// tidy gives an entry its number, takes personal data out and keeps to the lengths of the database.
// A second try leaves it as it is.
func tidy(c *Call) {
	if c.ID != "" {
		return
	}
	c.ID = uuid.NewString()
	c.Subject, c.OnBehalfOf = subject(c.Subject), subject(c.OnBehalfOf)
	c.Engine, c.Target = plain(c.Engine, 255), plain(c.Target, 512)
	c.Reason, c.Policy = plain(c.Reason, 1000), plain(c.Policy, 80)
	tables := make([]string, 0, min(len(c.Tables), maxTables))
	for _, t := range c.Tables[:min(len(c.Tables), maxTables)] {
		tables = append(tables, plain(t, 512))
	}
	if more := len(c.Tables) - maxTables; more > 0 {
		tables = append(tables, fmt.Sprintf("and %d more", more))
	}
	c.Tables = tables
}

// subject keeps the names we gave out ourselves. A name nobody knows can be anything, such as an address.
func subject(s string) string {
	if strings.HasPrefix(s, "unknown:") {
		return "unknown:" + plain(strings.TrimPrefix(s, "unknown:"), 200)
	}
	return cut(s, 255)
}

func plain(s string, most int) string {
	s, _ = personal.Clean(s, func(string) string { return "NULL" })
	return cut(strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), ""), most)
}

// cut counts letters, as the database does.
func cut(s string, most int) string {
	if r := []rune(s); len(r) > most {
		return string(r[:most-1]) + "…"
	}
	return s
}
