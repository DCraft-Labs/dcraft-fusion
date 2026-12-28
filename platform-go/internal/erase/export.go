package erase

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/person"
)

// Person is who a job is about, one person or many, for packages that erase in other places than the lake. It has no
// String method on purpose: never print it.
type Person struct{ p *people }

// FetchPerson asks the control plane, which refuses when a legal hold applies.
func FetchPerson(ctx context.Context, c *cp.Client, job *contract.Job) (Person, error) {
	p, err := fetchPeople(ctx, c, job)
	return Person{p}, err
}

// Values are the people whose value is known, in all their spellings as text.
func (p Person) Values() []string {
	var out []string
	for _, o := range p.p.all {
		if o.value != "" {
			out = append(out, person.Written(o.value)...)
		}
	}
	return out
}

// OnlyHashes tells whether at least one of them is known only by the keyed hash.
func (p Person) OnlyHashes() bool { return len(p.p.hashes) > 0 }

// Is tells whether one of the spellings of a value, see the package person, stands for one of them.
func (p Person) Is(spellings []string) bool { return p.p.finder().find(spellings) != nobody }

// CheckNumbers refuses people who cannot be kept out of a column of numbers.
func (p Person) CheckNumbers() error { return p.p.checkNumbers() }

func (p Person) Column() string { return p.p.column }

// ColumnMayBeMissing: it is a hash column, and no row with it may have been written yet.
func (p Person) ColumnMayBeMissing() bool { return p.p.maybeMissing }

// Requests are the requests the job works for.
func (p Person) Requests() []string { return slices.Sorted(maps.Keys(p.p.requests(nil))) }

// Same tells whether q is about the same people.
func (p Person) Same(q Person) bool { return p.p.same(q.p) }

// Hide removes the person from an error message. It works before the person is known, too.
func (p Person) Hide(err error) error { return p.p.hide(err) }

// Record writes a step of an erasure to the ledger. facts must not name the person.
func Record(ctx context.Context, c *cp.Client, job *contract.Job, requestID, action string, facts map[string]any) error {
	facts["action"], facts["job_id"], facts["table_ref"] = action, job.ID, *job.TableRef
	// What was done must be recorded even when the job is being stopped.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var err error
	for range 3 {
		if err = c.Evidence(ctx, job.BankID, "service:lakeops", "erasure", requestID, facts); err == nil {
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("%s, but the ledger entry failed: %w", action, err)
}
