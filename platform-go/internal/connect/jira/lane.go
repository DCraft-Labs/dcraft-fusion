package jira

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// lane is work beside the main work, with its own requests per second. It counts what one round
// costs, to know how soon the next one may begin.
//
// Logins with OAuth have a number of points for each hour: one for a request, one for each issue
// in the answer, two for each person, group member, role or permission. When they are used up, Jira refuses
// everything until the next hour, which would stop changes of rights for much longer than reading
// them less often. API tokens have no such limit.
// https://developer.atlassian.com/cloud/jira/platform/rate-limiting/
type lane struct {
	c     *appkit.Client
	share float64       // of the points of an hour
	each  time.Duration // the time that one request is worth, for work that is not urgent
	asked atomic.Int64
	spent atomic.Int64
}

const pointsAnHour = 65_000

type laneKey struct{}

// in marks the requests of a round.
func (l *lane) in(ctx context.Context) context.Context {
	l.asked.Store(0)
	l.spent.Store(0)
	return context.WithValue(ctx, laneKey{}, l)
}

// rest is the time that must lie between the beginning of this round and the next one.
func (l *lane) rest(points bool) time.Duration {
	d := time.Duration(l.asked.Load()) * l.each
	if points {
		d = max(d, time.Duration(float64(l.spent.Load())/(pointsAnHour*l.share)*float64(time.Hour)))
	}
	return d
}

// cost counts points for the things in an answer.
func cost(ctx context.Context, points int) {
	if l, ok := ctx.Value(laneKey{}).(*lane); ok {
		l.spent.Add(int64(points))
	}
}

func (g *source) client(ctx context.Context) *appkit.Client {
	if l, ok := ctx.Value(laneKey{}).(*lane); ok {
		l.asked.Add(1)
		l.spent.Add(1)
		return l.c
	}
	return g.c
}

func (g *source) get(ctx context.Context, path string, out any) error {
	return g.client(ctx).Get(ctx, g.base+"/rest/api/3/"+path, out)
}

func (g *source) post(ctx context.Context, path string, in, out any) error {
	_, err := g.client(ctx).JSON(ctx, http.MethodPost, g.base+"/rest/api/3/"+path, in, out)
	return err
}

// refused says that Jira does not give an answer to this question, while the login still works.
func refused(err error) bool {
	return err != nil && appkit.Lasting(err) && appkit.Status(err) != http.StatusUnauthorized && !appkit.Setup(err)
}
