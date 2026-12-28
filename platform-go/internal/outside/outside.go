// Package outside erases a person from systems that this product does not own: the source databases, Kafka topics,
// Redis, Feast and the applications of other vendors. It runs in the connect service. Nothing here happens before somebody has set up the place, with
// an account of its own; in a database also not before a second person has approved the rows that were counted.
package outside

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/worker"
)

const (
	JobCheck = "place_check" // the login, its rights and the names of tables or topics; about nobody
	JobLook  = "place_look"  // counts what is there of the person; changes nothing
	JobErase = "place_erase"
)

// place is one system, as the control plane describes it.
type place struct {
	Way      string           `json:"way"`      // database, kafka, redis, feast or an application, see apps.go
	Login    json.RawMessage  `json:"login"`    // of a database that this product reads by itself: proof.Login
	Kind     string           `json:"kind"`     // postgres, mysql, mongodb, sqlserver or oracle
	Settings connect.Settings `json:"settings"` // of all others
	Items    []item           `json:"items"`
	Approved map[string]int64 `json:"approved"`  // rows per part that a second person has seen
	ReadOnly bool             `json:"read_only"` // the owner deletes; we only look, with the login that reads the source
	Now      time.Time        `json:"-"`
	// Of an application: what earlier jobs found and did, and the records a second person has let go.
	Kept        kept                `json:"kept"`
	ApprovedIDs map[string][]string `json:"approved_ids"`
}

// item is one table, topic, or name in Redis. Which fields count depends on the place.
type item struct {
	Schema  string `json:"schema,omitempty"`
	Name    string `json:"name"`
	Column  string `json:"column,omitempty"`   // who the row is about. Empty in a database: rows that point to a person's row
	Type    string `json:"type,omitempty"`     // Redis: key, hash, set or sorted set
	InValue bool   `json:"in_value,omitempty"` // Kafka: the column is in the value, not in the key
}

// part is what was found or done in one of them. It never names the person.
type part struct {
	Name   string     `json:"name"`
	Rows   int64      `json:"rows"`
	How    string     `json:"how,omitempty"`
	Effect string     `json:"effect"`          // delete, cascade, clear (a foreign key is emptied), tombstone, expires, none
	Until  *time.Time `json:"until,omitempty"` // when it is gone by itself
	Stuck  string     `json:"stuck,omitempty"` // why nothing can remove it
}

// report is the result of a job. Blocked says why nothing was done, or cannot be done.
type report struct {
	Parts   []part   `json:"parts"`
	Blocked string   `json:"blocked,omitempty"`
	Notes   []string `json:"notes,omitempty"`
	Left    int64    `json:"left"` // of the person, after the erasure or when only looked
	Keep    *kept    `json:"keep,omitempty"`
}

func (r *report) add(p part) {
	r.Parts = append(r.Parts, p)
	r.Left += p.Rows
}

// system is one kind of place. Every method works on a fresh connection.
type system interface {
	Check(ctx context.Context) (*report, error)
	Look(ctx context.Context, who erase.Person) (*report, error)
	Erase(ctx context.Context, who erase.Person) (*report, error)
	Close() error
}

type runner struct{ cp *cp.Client }

// Run does the jobs until ctx ends.
func Run(ctx context.Context, c *cp.Client) {
	host, _ := os.Hostname()
	w := &worker.Worker{CP: c, Name: "outside-" + host, Lease: 2 * time.Minute, Idle: 5 * time.Second, Parallel: 2}
	r := &runner{cp: c}
	w.Handle(JobCheck, r.guarded(false, func(ctx context.Context, s system, _ erase.Person) (*report, error) { return s.Check(ctx) }))
	w.Handle(JobLook, r.guarded(true, func(ctx context.Context, s system, who erase.Person) (*report, error) { return s.Look(ctx, who) }))
	w.Handle(JobErase, r.guarded(true, func(ctx context.Context, s system, who erase.Person) (*report, error) { return s.Erase(ctx, who) }))
	_ = w.Run(ctx) // it ends only with ctx
}

func (r *runner) guarded(aboutPerson bool, run func(context.Context, system, erase.Person) (*report, error)) worker.Handler {
	return func(ctx context.Context, job *contract.Job) (out any, err error) {
		var who erase.Person
		defer func() {
			if v := recover(); v != nil {
				out, err = nil, fmt.Errorf("panic: %v\n%s", v, debug.Stack())
			}
			if err != nil {
				if connect.IsFatal(err) {
					err = worker.Permanent(err)
				}
				err = who.Hide(err)
			}
		}()
		p := &place{Now: time.Now().UTC()}
		code, err := r.cp.Do(ctx, http.MethodGet, fmt.Sprintf("/privacy/jobs/%s/place?attempt=%d", job.ID, job.Attempt), nil, nil, p)
		if err != nil {
			if code >= 400 && code < 500 {
				err = worker.Permanent(err)
			}
			return nil, err
		}
		if aboutPerson { // refused when a legal hold applies by now
			if who, err = erase.FetchPerson(ctx, r.cp, job); err != nil {
				return nil, err
			}
		}
		s, err := open(ctx, p)
		if err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, s.Close()) }()
		return run(ctx, s, who)
	}
}

func open(ctx context.Context, p *place) (system, error) {
	switch p.Way {
	case "database":
		return openDatabase(ctx, p)
	case "kafka":
		return openKafka(ctx, p)
	case "redis", "feast":
		return openRedis(ctx, p)
	case "hubspot", "stripe", "salesforce", "atlassian":
		return openApp(p)
	}
	return nil, worker.Permanent(fmt.Errorf("this service cannot erase in a place of the kind %q", p.Way))
}
