package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// job = one batch of Redis entries moving through the pipeline reader -> prepare workers -> ordered committer.
type job struct {
	*Batch
	done     chan struct{}
	prepared []*Prepared
	err      error
}

// runConnection owns one connection's stream. Pipeline (commit order == stream order is what matters):
//
//	reader -> [prepare workers: compact, Arrow, write Parquet + delete files] -> ordered committer -> ack
func runConnection(ctx context.Context, rdb *redis.Client, cfg Config, cp *controlPlane, consumer, conn string) {
	s := newStream(ctx, rdb, cfg, cp, consumer, conn)
	w := openWriter(ctx, cfg, cp, conn, s.stats)
	s.warnOfSettings(w)
	go w.followChoices(ctx)
	sup := NewSuppressor(ctx, conn, w.schemas, cfg.StepTimeout, s.stats.RecordError)
	w.seal = newSealing(cp, conn, sup.key)
	work := make(chan *job, cfg.PrepWorkers)
	ordered := make(chan *job, cfg.PrepWorkers+1)
	for i := 0; i < cfg.PrepWorkers; i++ {
		go func() {
			for j := range work {
				j.err = prepareJob(ctx, w, j, cfg.StepTimeout, NewTransformer)
				close(j.done)
			}
		}()
	}
	agreed := openContracts(ctx, cp, conn, s.stats.RecordError)
	s.takeOver(ctx) // the guards are final only once no other sink can still change them
	g := loadGuards(ctx, s, cfg.Snapshot)
	var inFlight sync.WaitGroup // batches that are not acknowledged yet
	go commitJobs(ctx, w, s, sup, g.later, g.reloads, cfg, ordered, &inFlight)

	s.held = newTogether(g, s.alerts)
	send := func(b *Batch) {
		j := &job{Batch: b, done: make(chan struct{})}
		tSend := time.Now()
		inFlight.Add(1)
		ordered <- j // blocks when the pipeline is full: back-pressure to Redis
		work <- j
		phase(2, tSend)
	}
	for {
		for _, b := range s.held.next(s.read(ctx, cfg), w.inOneStep(), g.load.Open && g.load.Rows) {
			tParse := time.Now()
			// Everything that keeps rows of a batch out of the lake belongs here, in stream order.
			if b.replay != nil {
				inFlight.Wait() // everything before it has to be written, so that newer rows are known
				g.later.admit(conn, b)
			}
			w.useHistory(b)
			g.filter(conn, b)
			sup.Filter(b.Tables)                       // drops erased people; waits while the do-not-load list is not available
			agreed.filter(ctx, b, s.stats.RecordError) // data contracts; waits when one says to hold the table
			phase(1, tParse)
			send(b)
		}
	}
}

// openWriter tries until the destination can be opened: one connection's wrong settings must not stop the others.
func openWriter(ctx context.Context, cfg Config, cp *controlPlane, conn string, stats *ConnStats) *Writer {
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		w, err := NewWriter(ctx, cfg, cp, conn)
		if err == nil {
			return w
		}
		stats.RecordError(err)
		log.Printf("conn %s: %s -- retrying in %v", conn, failureText(err), wait)
		time.Sleep(wait)
	}
}

func (s *stream) warnOfSettings(w *Writer) {
	w.mu.Lock()
	warning := w.settings.Warning
	w.mu.Unlock()
	if warning != "" {
		s.alerts.raise("sink_storage_settings", "warning", "Storage keys are missing in the destination", warning, 1)
	}
}

// commitJobs is the ordered committer: strictly in stream order; ack only after the commit.
func commitJobs(ctx context.Context, w *Writer, s *stream, sup *Suppressor, later *laterChanges, rel *reloads, cfg Config, ordered <-chan *job, inFlight *sync.WaitGroup) {
	for j := range ordered {
		step := []*job{j}
		for j.More { // what follows becomes visible together with it
			j = <-ordered
			step = append(step, j)
		}
		tDone := time.Now()
		for _, j := range step {
			<-j.done
		}
		phase(6, tDone)
		var commitDur time.Duration
		for attempt := 1; ; attempt++ {
			err := prepareError(step)
			for _, j := range step {
				if err == nil {
					err = sup.BeforeCommit(j.Tables) // someone may have been erased since the batch was read
				}
			}
			if err == nil {
				tCommit := time.Now()
				err = commitStep(ctx, w, s, rel, step, cfg.StepTimeout)
				commitDur = time.Since(tCommit)
				phase(7, tCommit)
			}
			if err == nil {
				break
			}
			s.stats.RecordError(err)
			log.Printf("conn %s: %d batches failed (attempt %d): %s -- retrying, entries stay unacked", s.conn, len(step), attempt, failureText(err))
			if attempt == alertAttempt {
				s.alerts.raise("sink_stuck", "critical", "Changes cannot be written to the lake",
					"The lake writer keeps trying. Nothing is lost, but the tables fall behind until this is solved: "+failureText(err), 1)
			}
			time.Sleep(retryWait(attempt))
			w.forgetTables()
			if attempt >= 5 {
				if err := w.Reopen(ctx); err != nil {
					log.Printf("conn %s: %s", s.conn, failureText(err))
				}
				s.warnOfSettings(w)
			}
			for _, j := range step {
				for _, tb := range j.Tables {
					tb.again = true
				}
				// prepare again from the messages (the files of a failed attempt are orphans; upkeep sweeps them)
				j.err = prepareJob(ctx, w, j, cfg.StepTimeout, NewTransformer)
			}
		}
		tAck := time.Now()
		for i, j := range step {
			letters := j.deadLetters()
			s.finish(ctx, j.Batch, later.record(ctx, s, j.Batch, letters), rel, func() []deadLetter { return scrub(sup, s.alerts, letters) })
			took := commitDur
			if i > 0 {
				took = 0 // it was one commit
			}
			s.stats.RecordCommit(j.Tables, took)
			s.stats.RecordPosition(j.Safe)
			s.reportMisfits(j.Tables)
			inFlight.Done()
		}
		phase(8, tAck)
	}
}

func prepareError(step []*job) error {
	for _, j := range step {
		if j.err != nil {
			return j.err
		}
	}
	return nil
}

// commitStep writes the batches of a step to the catalog, in one commit when they are marked for that.
func commitStep(ctx context.Context, w *Writer, s *stream, rel *reloads, step []*job, timeout time.Duration) error {
	if last := step[len(step)-1]; last.Cut != (Mark{}) && w.inOneStep() {
		if err := s.beforeStep(ctx, last.Cut); err != nil {
			return err
		}
		err := commitOneStep(ctx, w, step, timeout)
		if !errors.Is(err, errNoOneStep) {
			return err
		}
		log.Printf("conn %s: %s", s.conn, failureText(err))
		s.giveUpOneStep(w)
	}
	for _, j := range step {
		err := rel.before(ctx, w, j.Batch)
		if err == nil {
			err = commitJob(ctx, w, j, timeout)
		}
		if err == nil {
			err = rel.after(ctx, w, s, j.Batch)
		}
		if err != nil {
			return err
		}
		rel.note(j.prepared)
	}
	return nil
}

// alertAttempt: people are told once, about half a minute after the first failure.
const alertAttempt = 6

// retryWait doubles up to a minute. Every attempt writes all files of the batch again, which costs a lot of CPU.
func retryWait(attempt int) time.Duration {
	return min(500*time.Millisecond<<min(attempt-1, 10), time.Minute)
}

// failureText tells the kind of failure. Storage and catalog errors may quote names of files and hosts, not values.
func failureText(err error) string {
	text := reasonOf(err)
	if len(text) > 500 {
		text = text[:500] + "..."
	}
	return text
}

func prepareJob(ctx context.Context, w *Writer, j *job, timeout time.Duration, trf transformerFn) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	inPrepare.Add(1)
	defer inPrepare.Add(-1)
	j.prepared = nil
	for _, tb := range j.Tables {
		tb.Counts = countOps(tb.Events) // here, off the ordered commit path
		ps, err := w.Prepare(ctx, tb, trf)
		if err != nil {
			return fmt.Errorf("%s: %w", tb.name(), err)
		}
		j.prepared = append(j.prepared, ps...)
	}
	return nil
}

func commitJob(ctx context.Context, w *Writer, j *job, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	inCommit.Add(1)
	defer inCommit.Add(-1)
	var events, commits int
	var ns int64
	for _, p := range j.prepared {
		d, err := w.Commit(ctx, p, j.Safe)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", p.NS, p.Name, err)
		}
		events += p.NEvents
		commits++
		ns += d.Nanoseconds()
	}
	totEvents.Add(int64(events))
	totCommits.Add(int64(commits))
	totCommitNs.Add(ns)
	return nil
}

// reportMisfits raises one alert per table with the columns, never the values.
func (s *stream) reportMisfits(tables map[string]*TableBatch) {
	for name, tb := range tables {
		if len(tb.Misfits) == 0 {
			continue
		}
		var cols []string
		total := 0
		for col, n := range tb.Misfits {
			cols = append(cols, col)
			total += n
		}
		s.stats.misfits.Add(int64(total))
		s.alerts.raise("sink_misfit", "warning", "Values do not fit "+name,
			fmt.Sprintf("Values of %s do not fit their column. The rows are in the lake with these fields empty, and the originals are in %s.", strings.Join(cols, ", "), misfitsColumn), total)
	}
}
