package connect

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

const (
	longestPause = 30 * time.Second
	logEvery     = time.Minute
)

// pause is how long a load waits after a page that the source needed took for.
func (a assignment) pause(took time.Duration) time.Duration {
	d := time.Duration(a.PagePause) * time.Millisecond
	if a.SlowPage != nil && took >= time.Duration(*a.SlowPage)*time.Millisecond {
		d = max(d, took) // the source is busy
	}
	return min(d, longestPause)
}

// Rest makes a load as gentle as the settings of the source ask for. Load calls it by itself; call it
// only after pages that are sent with Rows. took is how long the source needed for the page.
func (f *Feed) Rest(ctx context.Context, took time.Duration) {
	d := f.a.pause(took)
	if d <= 0 || f.sample != nil {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// LogDue says whether it is time to call LogRead again.
func (f *Feed) LogDue() bool { return f.sample == nil && time.Since(f.logTold) >= logEvery }

// LogRead tells up to what time the log of the source was read and stored, and how long the source
// keeps it, so that people are warned before something is deleted that was not read. kept is nil when
// that is not known or has no end; note then says which, and else what makes it longer.
func (f *Feed) LogRead(ctx context.Context, until time.Time, kept *time.Duration, note string) {
	f.logTold = time.Now()
	in := map[string]any{"read_until_ms": until.UnixMilli(), "note": cut(note, 1000)}
	if kept != nil {
		in["kept_seconds"] = max(int64(kept.Seconds()), 0)
	}
	if _, err := f.cp.Do(ctx, http.MethodPost, "/sources/"+f.a.SourceID+"/log-status", nil, in, nil); err != nil && ctx.Err() == nil {
		slog.Warn("it could not be told how far the log was read", "source", f.a.SourceID, "err", err)
	}
}
