package toolguard

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// Sender is the part of the control plane client that is needed here.
type Sender interface {
	Do(ctx context.Context, method, path string, header http.Header, in, out any) (int, error)
}

const perReport = 200

type toolReport struct {
	BankID      *string      `json:"bank_id"`
	Definitions []Definition `json:"definitions"`
	Answers     []Answers    `json:"answers"`
}

// Run sends what was seen every interval until ctx ends, then once more.
func (w *Watch) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			w.flush(last)
			return
		case <-t.C:
			w.flush(ctx)
		}
	}
}

// flush keeps what could not be sent for the next time.
func (w *Watch) flush(ctx context.Context) {
	for {
		out := toolReport{BankID: w.BankID, Definitions: []Definition{}, Answers: []Answers{}}
		w.mu.Lock()
		for tool, d := range w.waiting {
			if len(out.Definitions) == perReport {
				break
			}
			out.Definitions = append(out.Definitions, d)
			delete(w.waiting, tool)
		}
		for tool, a := range w.answers {
			if len(out.Answers) == perReport {
				break
			}
			out.Answers = append(out.Answers, a)
			delete(w.answers, tool)
		}
		w.mu.Unlock()
		if len(out.Definitions)+len(out.Answers) == 0 {
			return
		}
		if _, err := w.CP.Do(ctx, http.MethodPost, "/internal/access/tools", nil, out, nil); err != nil {
			slog.Error("changed tools were not reported yet", "tools", len(out.Definitions), "err", err)
			w.putBack(out)
			return
		}
	}
}

func (w *Watch) putBack(r toolReport) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, d := range r.Definitions {
		if _, newer := w.waiting[d.Tool]; !newer {
			w.waiting[d.Tool] = d
		}
	}
	for _, a := range r.Answers {
		if w.answers == nil {
			w.answers = map[string]Answers{}
		}
		now, there := w.answers[a.Tool]
		if there {
			a.Count += now.Count
			a.Blocked = a.Blocked || now.Blocked
		}
		w.answers[a.Tool] = a
	}
}
