package journal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

const mail = "ana.b@example.com"

// plane is a control plane that can be away or refuse.
type plane struct {
	mu   sync.Mutex
	code int
	got  []Call
}

func (p *plane) Do(_ context.Context, _, _ string, _ http.Header, in, _ any) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.code != 0 {
		return p.code, errors.New("no")
	}
	raw, _ := json.Marshal(in)
	var body struct{ Calls []Call }
	if err := json.Unmarshal(raw, &body); err != nil {
		return 500, err
	}
	p.got = append(p.got, body.Calls...)
	return 200, nil
}

func (p *plane) answer(code int) { p.mu.Lock(); p.code = code; p.mu.Unlock() }

func started(p *plane) *Journal { return &Journal{CP: p, running: true} }

func TestNothingIsLostWhileTheControlPlaneIsAway(t *testing.T) {
	p := &plane{}
	p.answer(503)
	j := started(p)
	for range 2500 {
		j.Add(Call{Decision: "allow"})
	}
	j.flush(t.Context())
	j.flush(t.Context())
	p.answer(0)
	j.flush(t.Context())
	seen := map[string]bool{}
	for _, c := range p.got {
		seen[c.ID] = true
	}
	if len(p.got) != 2500 || len(seen) != 2500 || len(j.waiting) != 0 {
		t.Fatalf("got %d calls with %d numbers, %d still waiting", len(p.got), len(seen), len(j.waiting))
	}
}

func TestAGapIsWrittenDown(t *testing.T) {
	p := &plane{}
	j := started(p)
	for range maxWaiting + 7 {
		j.Add(Call{Decision: "allow"})
	}
	j.flush(t.Context()) // makes room
	j.flush(t.Context())
	last := p.got[len(p.got)-1]
	if len(p.got) != maxWaiting+1 || last.Decision != "lost" || last.Reason != "7 calls could not be logged" {
		t.Fatalf("%d entries, last %+v", len(p.got), last)
	}
	// Entries that are refused must not hold up the ones after them, and are a gap too.
	p.got = nil
	p.answer(422)
	j.Add(Call{Decision: "allow"})
	j.flush(t.Context())
	p.answer(0)
	j.Add(Call{Decision: "deny"})
	j.flush(t.Context())
	if len(p.got) != 2 || p.got[0].Decision != "deny" || p.got[1].Decision != "lost" {
		t.Fatalf("after a refusal: %+v", p.got)
	}
}

func TestNoPersonalDataAndNoLongTexts(t *testing.T) {
	c := Call{Subject: "unknown:" + mail, Target: "db/resource:mail/" + mail, Engine: strings.Repeat("ü", 300), Reason: "for " + mail + "\x00\xff",
		Tables: make([]string, 150)}
	c.Tables[0] = "lake." + mail
	tidy(&c)
	raw, _ := json.Marshal(c)
	if strings.Contains(string(raw), "example.com") {
		t.Errorf("an address is in the log: %s", raw)
	}
	if len([]rune(c.Engine)) != 255 || len(c.Tables) != 101 || c.Tables[100] != "and 50 more" || strings.ContainsRune(c.Reason, 0) {
		t.Errorf("too long or unclean: %+v", c)
	}
	known := Call{Subject: "agent:" + mail} // the name an administrator gave the agent
	if tidy(&known); known.Subject != "agent:"+mail {
		t.Errorf("a registered name was changed: %s", known.Subject)
	}
}

func TestOnlyWhereAModuleIsOn(t *testing.T) {
	for options, want := range map[string]int{"cost": 0, "access": 1, "residency": 1} {
		p, e := &plane{}, policy.NewEngine(time.Hour)
		e.Load(contract.Bundle{Options: map[string]json.RawMessage{options: json.RawMessage(`{}`)}})
		j := started(p)
		j.Engine = e
		j.Add(Call{})
		if j.flush(t.Context()); len(p.got) != want {
			t.Errorf("%s: %d entries", options, len(p.got))
		}
	}
}

func TestRunSendsTheRestAtTheEnd(t *testing.T) {
	p, j := &plane{}, &Journal{}
	j.Add(Call{}) // not started: dropped
	(*Journal)(nil).Add(Call{})
	j.CP = p
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { j.Run(ctx, time.Hour); close(done) }()
	for {
		j.mu.Lock()
		on := j.running
		j.mu.Unlock()
		if on {
			break
		}
		time.Sleep(time.Millisecond)
	}
	j.Add(Call{Decision: "allow"})
	stop()
	<-done
	if len(p.got) != 1 {
		t.Fatalf("got %d entries", len(p.got))
	}
}

func TestAnswer(t *testing.T) {
	s := policy.NewState(contract.Bundle{Users: []contract.User{{ID: "1", Username: "ana"}}, Agents: []contract.Agent{{Subject: "bot"}}})
	c := Answer(s, []access.Caller{{Who: "bot", OnBehalfOf: "ana"}}, contract.Answer{Decision: "allow",
		Watched: []contract.Watched{{Decision: "deny", Policy: "p@1", Reason: "because"}}})
	if c.Subject != "agent:bot" || c.OnBehalfOf != "user:1" || c.Policy != "p@1" || c.Reason != "only watched, would be deny: because" {
		t.Errorf("%+v", c)
	}
}
