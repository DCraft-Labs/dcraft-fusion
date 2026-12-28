package search

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/worker"
)

// Jobs registers the slow work of this module. Payloads hold only IDs; settings with passwords
// are fetched when the work starts.
func (s *Service) Jobs(w *worker.Worker, client *cp.Client) {
	w.Handle("search_quality", func(ctx context.Context, job *contract.Job) (any, error) {
		var in struct {
			Collection
			Questions []Expected `json:"questions"`
		}
		if err := fetch(ctx, client, job, "quality", &in); err != nil {
			return nil, err
		}
		return s.quality(ctx, &in.Collection, in.Questions)
	})
	w.Handle("search_count", func(ctx context.Context, job *contract.Job) (any, error) {
		var in Collection
		if err := fetch(ctx, client, job, "collection", &in); err != nil {
			return nil, err
		}
		return s.count(ctx, &in)
	})
	w.Handle("search_leaks", func(ctx context.Context, job *contract.Job) (any, error) {
		var in Scan
		if err := fetch(ctx, client, job, "scan", &in); err != nil {
			return nil, err
		}
		out, err := s.Leaks(ctx, in)
		return out, final(err)
	})
	// Loading the tables again is work of the control plane. It is a job because it must wait until
	// the connect service writes the second copy.
	// Sending a document again that a person let through waits for the same reason.
	for kind, step := range map[string]string{"search_reload": "reload", "search_release": "release"} {
		w.Handle(kind, func(ctx context.Context, job *contract.Job) (any, error) {
			var out any
			code, err := client.Do(ctx, http.MethodPost, "/search/jobs/"+url.PathEscape(job.ID)+"/"+step, nil, nil, &out)
			return out, gone(code, err)
		})
	}
	w.Handle("search_remove", func(ctx context.Context, job *contract.Job) (any, error) {
		var in struct {
			Store    string           `json:"connector_type"`
			Settings connect.Settings `json:"settings"`
			Copy     string           `json:"copy"`
			Index    string           `json:"index"`
			Tables   [][2]string      `json:"tables"`
		}
		if err := fetch(ctx, client, job, "removal", &in); err != nil {
			return nil, err
		}
		err := vectors.RemoveCopy(ctx, in.Store, in.Settings, in.Copy, in.Index, in.Tables)
		return map[string]any{"tables": len(in.Tables)}, final(err)
	})
}

// fetch asks the control plane for everything that a job needs.
func fetch(ctx context.Context, client *cp.Client, job *contract.Job, what string, out any) error {
	code, err := client.Do(ctx, http.MethodGet, "/search/jobs/"+url.PathEscape(job.ID)+"/"+what, nil, nil, out)
	return gone(code, err)
}

func gone(code int, err error) error {
	if code == http.StatusNotFound || code == http.StatusConflict {
		return worker.Permanent(errors.New("the collection, store or connection of this job is not there any more"))
	}
	return err
}

// final keeps a job from trying again what only a person can change. Other jobs try twice.
func final(err error) error {
	if errors.Is(err, vectors.ErrNotReady) {
		return worker.Permanent(err)
	}
	return err
}

// Expected is a question with the documents that should be found.
type Expected struct {
	ID       string `json:"question_id"`
	Question string `json:"question"`
	Person
	Documents []string `json:"documents"`
}

// Quality is how well the questions of one collection are answered.
type Quality struct {
	Model     string        `json:"model"`
	Questions int           `json:"questions"`
	Found     int           `json:"found"` // questions with at least one expected document in the first ten
	Expected  int           `json:"expected_documents"`
	Hits      int           `json:"found_documents"`
	Rank      float64       `json:"mean_reciprocal_rank"`
	Each      []QualityLine `json:"each"`
}

type QualityLine struct {
	ID       string `json:"question_id"`
	Rank     int    `json:"rank"` // of the first expected document; 0 when none was found
	Found    int    `json:"found"`
	Expected int    `json:"expected"`
	Note     string `json:"note,omitempty"`
}

const qualityHits = 10

func (s *Service) quality(ctx context.Context, x *Collection, list []Expected) (any, error) {
	if len(list) == 0 {
		return nil, worker.Permanent(errors.New("this collection has no questions yet"))
	}
	out := map[string]*Quality{}
	for name, next := range map[string]bool{"now": false, "next": true} {
		if next && !x.Settings.Bool("change_model", false) {
			continue
		}
		q, err := s.measure(ctx, x, next, list)
		if err != nil {
			return nil, final(err)
		}
		out[name] = q
	}
	return out, nil
}

func (s *Service) measure(ctx context.Context, x *Collection, next bool, list []Expected) (*Quality, error) {
	r, done, err := s.Catalog.Reader(ctx, x, next)
	if err != nil {
		return nil, err
	}
	defer done()
	q := &Quality{Model: r.Model(), Questions: len(list), Each: []QualityLine{}}
	for _, e := range list {
		got, err := try(ctx, r, e.Person, e.Question, qualityHits)
		if err != nil {
			return nil, err
		}
		line := QualityLine{ID: e.ID, Expected: len(e.Documents)}
		if len(got.Documents) == 0 {
			line.Note = got.Note
		}
		want := map[string]bool{}
		for _, d := range e.Documents {
			want[d] = true
		}
		for i, d := range got.Documents {
			if want[d] {
				if line.Found++; line.Rank == 0 {
					line.Rank = i + 1
				}
			}
		}
		if line.Rank > 0 {
			q.Found, q.Rank = q.Found+1, q.Rank+1/float64(line.Rank)
		}
		q.Expected, q.Hits, q.Each = q.Expected+line.Expected, q.Hits+line.Found, append(q.Each, line)
	}
	q.Rank /= float64(len(list))
	return q, nil
}

func (s *Service) count(ctx context.Context, x *Collection) (any, error) {
	r, done, err := s.Catalog.Reader(ctx, x, false)
	if err != nil {
		return nil, final(err)
	}
	defer done()
	var other *vectors.Reader
	if x.Settings.Bool("change_model", false) {
		next, done, err := s.Catalog.Reader(ctx, x, true)
		if err != nil {
			return nil, final(err)
		}
		defer done()
		other = next
	}
	now, diff, err := r.Count(ctx, other)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"now": now}
	if other != nil {
		next, _, err := other.Count(ctx, nil)
		if err != nil {
			return nil, err
		}
		for i, id := range diff.IDs {
			var f Finding
			f.add(id)
			diff.IDs[i] = f.IDs[0]
		}
		out["next"], out["difference"] = next, diff
	}
	return out, nil
}
