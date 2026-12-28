package outside

import (
	"context"
	"errors"
	"fmt"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/kafka"
	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/worker"
)

// kafkaSystem takes a person out of topics as far as Kafka lets anybody do that: by tombstones where a topic is
// compacted, and by waiting where its messages have a limit in time. A topic with neither is a finding.
type kafkaSystem struct {
	*kafka.Forgetter
	place *place
}

func openKafka(ctx context.Context, p *place) (system, error) {
	f, err := kafka.Forget(ctx, p.Settings)
	if err != nil {
		return nil, err
	}
	return &kafkaSystem{f, p}, nil
}

const (
	never = "%s keeps its messages without a limit in time and is not compacted, so nothing removes one person from it. Set retention.ms, or cleanup.policy=compact with the person as the key"
	slack = 15 * time.Minute // Kafka looks for old files every 5 minutes and deletes them a minute later
)

func (k *kafkaSystem) Check(ctx context.Context) (*report, error) {
	r := &report{Parts: []part{}}
	for _, i := range k.place.Items {
		how, err := k.Keeping(ctx, i.Name)
		if err != nil {
			return nil, err
		}
		switch {
		case !how.Compacted && how.For == 0:
			r.Notes = append(r.Notes, fmt.Sprintf(never, i.Name))
		case how.Compacted:
			r.Notes = append(r.Notes, i.Name+" is compacted. For each key of a person a message without a value is written (a tombstone). This user needs the right Write, which can only be seen when it is used")
		default:
			r.Notes = append(r.Notes, fmt.Sprintf("Messages of %s are gone at the latest %s after they were written. Nothing is written to it", i.Name, days(how.For+how.Segment+slack)))
		}
	}
	return r, nil
}

func days(d time.Duration) string {
	if d > 48*time.Hour {
		return fmt.Sprintf("%d days", int((d+24*time.Hour-1)/(24*time.Hour)))
	}
	return fmt.Sprintf("%d hours", int((d+time.Hour-1)/time.Hour))
}

func (k *kafkaSystem) Look(ctx context.Context, who erase.Person) (*report, error) {
	return k.run(ctx, who, false)
}
func (k *kafkaSystem) Erase(ctx context.Context, who erase.Person) (*report, error) {
	return k.run(ctx, who, true)
}

func (k *kafkaSystem) run(ctx context.Context, who erase.Person, mark bool) (*report, error) {
	r := &report{}
	for _, i := range k.place.Items {
		how, err := k.Keeping(ctx, i.Name)
		if err != nil {
			return nil, err
		}
		found, err := k.Forgetter.Look(ctx, kafka.Where{Topic: i.Name, Field: i.Column, InValue: i.InValue}, func(v any) bool { return isPerson(who, v) })
		if err != nil {
			return nil, err
		}
		p := part{Name: i.Name, Rows: found.Messages, How: "in the key", Effect: "none"}
		if i.InValue {
			p.How = "in the value"
		}
		if i.Column != "" {
			p.How += ", field " + i.Column
		}
		if found.Unread > 0 {
			p.Stuck = fmt.Sprintf("%d message(s) of %s could not be read, so nobody can say whether they are about this person: %s", found.Unread, i.Name, found.Why())
		}
		if found.Messages > 0 {
			if how.For > 0 {
				// The file with the message is closed after segment.ms at the latest, and goes when its newest message is too old.
				from := found.Newest
				if from.Before(k.place.Now) {
					from = k.place.Now // somebody may still have written to the same file until now
				}
				gone := from.Add(how.Segment + how.For + slack).UTC().Truncate(time.Second)
				p.Effect, p.Until = "expires", &gone
			}
			if how.Compacted {
				p.Effect = "tombstone"
				if mark {
					n, err := k.Mark(ctx, i.Name, found)
					if err != nil {
						return nil, err
					}
					r.Notes = append(r.Notes, fmt.Sprintf("%s: %d tombstone(s) written. Kafka removes the older messages when it next compacts the topic, and gives no date for that; the tombstones themselves go after delete.retention.ms", i.Name, n))
				}
			}
			if p.Effect == "none" && p.Stuck == "" {
				p.Stuck = fmt.Sprintf(never, i.Name)
			}
		}
		r.add(p)
	}
	return r, nil
}

// isPerson compares a value of a message or a name in Redis with the person.
func isPerson(who erase.Person, v any) bool {
	switch x := v.(type) {
	case nil, bool, map[string]any, []any:
		return false
	case string:
		return who.Is(connect.PersonTexts(connect.String, x))
	case []byte:
		return who.Is(connect.PersonTexts(connect.Binary, x))
	}
	return who.Is(connect.PersonTexts(connect.Decimal, v))
}

var errNoItems = worker.Permanent(errors.New("the place names nothing to look at"))
