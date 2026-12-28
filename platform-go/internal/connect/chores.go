package connect

import (
	"context"
	"net/http"
	"time"
)

// Worker is a Destination with work of its own, such as filling a second copy.
type Worker interface {
	// Work does one short step of a few seconds. Nothing is written meanwhile. more is true when
	// there is more to do now. An error is treated like one of Apply.
	Work(ctx context.Context) (more bool, err error)
}

const betweenWork = 10 * time.Second

// chores calls the Worker between batches.
type chores struct {
	last time.Time
	more bool
}

func (c *chores) do(ctx context.Context, d *delivery, quiet bool) error {
	w, ok := d.dest.(Worker)
	if !ok || !(c.more && quiet) && time.Since(c.last) < betweenWork {
		return nil
	}
	err := d.alone(ctx, func() (err error) {
		c.more, err = w.Work(ctx)
		return err
	})
	c.last = time.Now()
	return err
}

// opened is what a destination is opened with.
type opened struct {
	Kind     string   `json:"connector_type"`
	Settings Settings `json:"settings"`
}

func (d *delivery) settings(ctx context.Context) (in opened, err error) {
	code, err := d.w.CP.Do(ctx, http.MethodGet, "/connect/destinations/"+d.conn, nil, nil, &in)
	if code == http.StatusNotFound {
		err = errRemoved
	}
	return in, err
}

// lookAgain is how often changed settings are looked for.
func (w *Writer) lookAgain() time.Duration {
	if w.Look > 0 {
		return w.Look
	}
	return time.Minute
}
