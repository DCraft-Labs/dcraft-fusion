package shortcut

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Policyd asks policyd for plans, and sends it what happened a few times a minute.
type Policyd struct {
	url, token string
	http       *http.Client
	events     chan Event
}

const tellEvery = 5 * time.Second

func NewPolicyd(url, token string, client *http.Client) *Policyd {
	return &Policyd{url: strings.TrimSuffix(url, "/"), token: token, http: client, events: make(chan Event, 10_000)}
}

func (p *Policyd) Plan(ctx context.Context, sql, catalog string) (out Plan, err error) {
	return out, p.post(ctx, "/v1/shortcuts/plan", map[string]string{"sql": sql, "catalog": catalog}, &out)
}

// Tell never waits. When policyd is away for long, events are lost and the reports show less.
func (p *Policyd) Tell(e Event) {
	select {
	case p.events <- e:
	default:
	}
}

// Run sends the events, also when there are none: that shows that the service is in use.
func (p *Policyd) Run(ctx context.Context) {
	t := time.NewTicker(tellEvery)
	defer t.Stop()
	batch := []Event{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	fill:
		for len(batch) < cap(p.events) {
			select {
			case e := <-p.events:
				batch = append(batch, e)
			default:
				break fill
			}
		}
		if err := p.post(ctx, "/v1/shortcuts/tell", map[string]any{"events": batch}, nil); err != nil {
			slog.Warn("policyd was not told", "events", len(batch), "err", err)
			continue
		}
		batch = []Event{}
	}
}

func (p *Policyd) post(ctx context.Context, path string, in, out any) error {
	ctx, end := context.WithTimeout(ctx, 5*time.Second)
	defer end()
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+p.token)
	r.Header.Set("Content-Type", "application/json")
	res, err := p.http.Do(r)
	if err != nil {
		return errors.New("policyd does not answer")
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("policyd answered %d", res.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

// Check tells policyd when a part that shortcuts need does not answer, and when it does again.
func (f *Front) Check(ctx context.Context, every time.Duration) {
	last := "never checked"
	for {
		why := f.broken(ctx)
		f.sick.Store(why != "")
		if why != last && ctx.Err() == nil {
			last = why
			if why == "" {
				f.Policy.Tell(Event{Kind: "fine"})
			} else {
				slog.Warn("shortcuts are not possible now", "why", why)
				f.Policy.Tell(Event{Kind: "problem", Why: why})
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (f *Front) broken(ctx context.Context) string {
	if _, err := f.Catalog.Look(ctx, nil); err != nil {
		return err.Error()
	}
	if f.Duck != nil {
		if err := f.Duck.alive(ctx); err != nil {
			return err.Error()
		}
	}
	return ""
}
