package salesforce

import (
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// budget keeps our requests under a share of what the organisation may make in 24 hours, because
// all its other integrations live from the same number. Requests that are not used are saved for
// up to an hour, so that a busy moment is not slowed down.
type budget struct {
	share float64 // of the daily limit, from 0 to 1

	mu    sync.Mutex
	limit float64 // of the organisation in 24 hours. 0: not known yet
	used  float64 // by everybody
	left  float64 // what we may still ask at once. Below zero we were too fast
	at    time.Time
	told  time.Time
}

const (
	pause    = 10 * time.Minute // the longest wait between two polls because of the limit
	nearFull = 0.95             // of the daily limit, used by everybody together
)

// Every answer tells how much of the daily limit is used:
// https://developer.salesforce.com/docs/atlas.en-us.api_rest.meta/api_rest/headers_api_usage.htm
var usage = regexp.MustCompile(`(?:^|[\s;,])api-usage=(\d+)/(\d+)`)

func (b *budget) heard(h http.Header) {
	m := usage.FindStringSubmatch(h.Get("Sforce-Limit-Info"))
	if m == nil {
		return
	}
	used, _ := strconv.ParseFloat(m[1], 64)
	limit, _ := strconv.ParseFloat(m[2], 64)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used = used; limit > 0 && limit != b.limit {
		if b.limit == 0 {
			b.left, b.at = limit*b.share/24, time.Now()
		}
		b.limit = limit
	}
}

// spend counts one request.
func (b *budget) spend() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	b.left--
}

func (b *budget) refill() {
	hour := b.limit * b.share / 24
	b.left = max(-hour*pause.Hours(), min(hour, b.left+hour*time.Since(b.at).Hours()))
	b.at = time.Now()
}

// wait says how long to wait before the next round.
func (b *budget) wait() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit == 0 {
		return 0
	}
	b.refill()
	why, d := "", time.Duration(0)
	if b.used > nearFull*b.limit {
		why, d = "all users of this organisation together have nearly used up its daily API requests", pause
	} else if b.left < 0 {
		why = "the share of the daily API requests that this source may use is too small for these intervals"
		d = min(pause, time.Duration(-b.left/(b.limit*b.share)*24*float64(time.Hour)))
	}
	if why != "" && time.Since(b.told) > time.Hour {
		b.told = time.Now()
		slog.Warn("Salesforce is read less often, so changes and removed rights arrive later", "reason", why,
			"daily_requests", int(b.limit), "used_by_all", int(b.used), "our_share", fmt.Sprintf("%.0f%%", 100*b.share))
	}
	return d
}
