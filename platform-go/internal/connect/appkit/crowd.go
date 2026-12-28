package appkit

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Crowd reads people and groups again and again beside the main work, so that a long file or a
// first load never keeps somebody in a group they have left. The main work takes the newest
// list with Take, because the rows of one source are sent by one goroutine.
type Crowd struct {
	Every time.Duration                                  // from the beginning of one reading to the next
	Read  func(ctx context.Context) ([]Principal, error) // the complete list, or an error
	// Since is for a Read that keeps parts of earlier readings: when the oldest part was read.
	Since func() time.Time

	mu     sync.Mutex
	newest *crowd
	bell   chan struct{}
}

type crowd struct {
	list []Principal
	from time.Time // nothing that happened before is missing
	err  error
}

// Start begins to read, until ctx ends. The first reading starts at once.
func (c *Crowd) Start(ctx context.Context) {
	c.newest, c.bell = nil, make(chan struct{}, 1)
	go func() {
		for {
			began := time.Now()
			one := &crowd{from: began}
			one.err = Calm(func() (err error) { one.list, err = c.Read(ctx); return err })()
			if ctx.Err() != nil {
				return
			}
			if c.Since != nil && one.err == nil {
				if at := c.Since(); at.Before(began) {
					one.from = at
				}
			}
			c.mu.Lock()
			c.newest = one
			c.mu.Unlock()
			select {
			case c.bell <- struct{}{}:
			default:
			}
			// After an error the main work stops too, and the source starts again.
			if one.err != nil || sleep(ctx, c.Every-time.Since(began)) != nil {
				return
			}
		}
	}()
}

// Take returns the newest list, once.
func (c *Crowd) Take() (list []Principal, from time.Time, ok bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	one := c.newest
	if c.newest = nil; one == nil {
		return nil, time.Time{}, false, nil
	}
	return one.list, one.from, one.err == nil, one.err
}

// Sleep waits for d, or until there is something to take.
func (c *Crowd) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 || c.bell == nil {
		return sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
	case <-c.bell:
	}
	return nil
}

// Bring sends the newest list, if there is one. It may be called in the middle of a first load.
func (c *Crowd) Bring(ctx context.Context, o *Out, d *Directory, p *Pulses) error {
	list, from, ok, err := c.Take()
	if err != nil || !ok {
		return err
	}
	return o.Aside(ctx, func() error {
		if err := d.Sync(ctx, o, list); err != nil {
			return err
		}
		if err := o.Flush(ctx); err != nil {
			return err
		}
		if p.People == nil {
			p.People = &Pulse{}
		}
		p.People.Done(from)
		return nil
	})
}

// Pulse measures how long a change of rights really takes until it is on its way to the
// destinations. It is stored with the position, and the console shows it.
type Pulse struct {
	// Everything that happened at the source before this moment was delivered.
	From time.Time `json:"from"`
	// Worst is the longest delay of the last hour in seconds, Rounds how many readings it had.
	Worst  float64 `json:"worst_seconds"`
	Rounds int     `json:"rounds"`

	past []lap
}

type lap struct {
	at    time.Time
	delay time.Duration
}

// Done says that everything up to from was delivered just now. A change that came right after
// the reading before had to wait the longest: from then until now, a stop in between included.
func (p *Pulse) Done(from time.Time) { p.done(from, time.Now()) }

func (p *Pulse) done(from, now time.Time) {
	delay := now.Sub(from)
	if !p.From.IsZero() {
		delay = now.Sub(p.From)
	}
	p.past = append(slices.DeleteFunc(p.past, func(l lap) bool { return now.Sub(l.at) > time.Hour }), lap{at: now, delay: delay})
	p.From, p.Rounds, p.Worst = from, len(p.past), 0
	for _, l := range p.past {
		p.Worst = max(p.Worst, l.delay.Seconds())
	}
}

// Pulses is what a source reports about its rights. The control plane reads it from the state,
// so its names are part of the contract with app/services/platform/rights_delay.py.
type Pulses struct {
	People *Pulse `json:"people,omitempty"` // people, groups and who is in them
	Items  *Pulse `json:"items,omitempty"`  // who may see each item
	// Waiting counts folders whose new rights still have to be brought to the items below.
	Waiting int `json:"waiting,omitempty"`
}
