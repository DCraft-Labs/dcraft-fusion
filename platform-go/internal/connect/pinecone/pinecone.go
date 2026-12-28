// Package pinecone keeps pieces of text with their embeddings in one index of Pinecone, with one
// namespace per table and one for its records.
package pinecone

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func init() { vectors.Register("pinecone", openStore) }

const (
	control  = "https://api.pinecone.io"
	version  = "2026-10"
	mostName = 200
	ready    = 5 * time.Minute // for a new index
	visible  = 3 * time.Minute // for a write
)

type object = map[string]any

type store struct {
	control *vectors.API
	data    *vectors.API // once the address of the index is known
	open    func(name, address string) (*vectors.API, error)
	cfg     vectors.Config
	index   string
	cloud   string
	region  string
	// Pinecone numbers the writes of a namespace. A read is up to date when it has seen the last one.
	wrote, saw map[string]int64
}

func openStore(_ context.Context, s connect.Settings, c vectors.Config) (vectors.Store, error) {
	if err := s.Need("api_key", "index"); err != nil {
		return nil, err
	}
	tlsConfig, err := vectors.TLS("", true)
	if err != nil {
		return nil, err
	}
	st, err := newStore(s, c, control, false, tlsConfig)
	if err != nil {
		return nil, err
	}
	return st, nil
}

func newStore(s connect.Settings, c vectors.Config, address string, plain bool, tlsConfig *tls.Config) (*store, error) {
	head := http.Header{}
	head.Set("Api-Key", s.Str("api_key"))
	head.Set("X-Pinecone-Api-Version", version)
	st := &store{cfg: c, index: s.Str("index"), cloud: s.Str("cloud"), region: s.Str("region"), wrote: map[string]int64{}, saw: map[string]int64{}}
	st.open = func(name, address string) (*vectors.API, error) {
		return vectors.NewAPI(name, address, plain, head, tlsConfig)
	}
	var err error
	st.control, err = st.open("Pinecone", address)
	return st, err
}

func (s *store) Close() error {
	s.control.Close()
	if s.data != nil {
		s.data.Close()
	}
	return nil
}

func namespace(full string) string {
	return vectors.Safe(full, strings.Map(func(r rune) rune {
		if r <= ' ' || r > '~' {
			return '_'
		}
		return r
	}, full), mostName)
}

func pieces(p *vectors.Place) string  { return namespace(p.Name()) }
func records(p *vectors.Place) string { return namespace(vectors.RecordsOf(p.Name())) }

func distance(metric string) string {
	return map[string]string{"cosine": "cosine", "dot": "dotproduct", "l2": "euclidean"}[metric]
}

type description struct {
	Host   string `json:"host"`
	Status struct {
		Ready bool   `json:"ready"`
		State string `json:"state"`
	} `json:"status"`
	Schema struct {
		Fields map[string]struct {
			Type      string `json:"type"`
			Dimension int    `json:"dimension"`
			Metric    string `json:"metric"`
		} `json:"fields"`
	} `json:"schema"`
}

func (s *store) describe(ctx context.Context) (d description, found bool, err error) {
	_, err = s.control.Do(ctx, http.MethodGet, "/indexes/"+url.PathEscape(s.index), nil, nil, &d)
	if vectors.Status(err) == http.StatusNotFound {
		return d, false, nil
	}
	return d, err == nil, vectors.Explain(err)
}

func (s *store) fits(d description) error {
	v, ok := d.Schema.Fields["_values"]
	if !ok || v.Type != "dense_vector" {
		return connect.Fatal(fmt.Errorf("the index %s was made for documents or sparse vectors. Name a new index and it is made the right way", s.index))
	}
	if v.Dimension != s.cfg.Dims || v.Metric != distance(s.cfg.Metric) {
		return connect.Fatal(fmt.Errorf("the index %s holds %d dimensions with the distance %q, but the settings need %d and %q",
			s.index, v.Dimension, v.Metric, s.cfg.Dims, distance(s.cfg.Metric)))
	}
	return nil
}

func (s *store) Check(ctx context.Context) error {
	if len(s.cfg.Forms) > 0 && !s.words() {
		return connect.Fatal(errors.New("Pinecone can search for words only with the distance dot. Choose it, or leave the word forms empty"))
	}
	d, found, err := s.describe(ctx)
	if err != nil {
		return err
	}
	if found {
		return s.fits(d)
	}
	if s.cloud == "" || s.region == "" {
		return connect.Fatal(fmt.Errorf("there is no index %s. Fill in the cloud and region to have it made", s.index))
	}
	return nil
}

// connect finds the address of the index, and makes the index when it is not there.
func (s *store) connect(ctx context.Context) error {
	if err := s.Check(ctx); err != nil {
		return err
	}
	until := time.Now().Add(ready)
	for made := false; ; {
		d, found, err := s.describe(ctx)
		if err != nil {
			return err
		}
		if !found && !made {
			in := object{"name": s.index, "deployment": object{"deployment_type": "managed", "cloud": s.cloud, "region": s.region},
				"schema": object{"fields": object{"_values": object{"type": "dense_vector", "dimension": s.cfg.Dims, "metric": distance(s.cfg.Metric)}}}}
			if _, err := s.control.Do(ctx, http.MethodPost, "/indexes", nil, in, nil); err != nil && vectors.Status(err) != http.StatusConflict {
				return vectors.Explain(err)
			}
			made = true
			continue
		}
		if found && d.Status.Ready && d.Host != "" {
			if err := s.fits(d); err != nil {
				return err
			}
			address := d.Host
			if !strings.Contains(address, "://") {
				address = "https://" + address
			}
			s.data, err = s.open("Pinecone", address)
			return err
		}
		if time.Now().After(until) {
			return fmt.Errorf("the index %s is not ready (%s)", s.index, d.Status.State)
		}
		if err := pause(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (s *store) Create(ctx context.Context, p *vectors.Place) error {
	for _, c := range p.Columns {
		if strings.HasPrefix(c.Name, "$") {
			return connect.Fatal(fmt.Errorf("Pinecone does not allow the name %s. Leave the column out with \"columns to keep\"", c.Name))
		}
	}
	if s.data == nil {
		if err := s.connect(ctx); err != nil {
			return err
		}
	}
	names := []string{records(p)}
	if !p.RecordsOnly {
		names = append(names, pieces(p))
	}
	for _, ns := range names {
		if _, known := s.wrote[ns]; known {
			continue
		}
		// What an earlier run wrote may not be visible yet. A write that changes nothing gets a
		// number after all of those, and reads then wait for it.
		if err := s.write(ctx, ns, "/vectors/delete", object{"ids": []string{"-"}, "namespace": ns}); err != nil {
			return err
		}
	}
	return nil
}

// write sends one change and remembers its number.
func (s *store) write(ctx context.Context, ns, path string, in object) error {
	head, err := s.data.Do(ctx, http.MethodPost, path, nil, in, nil)
	if vectors.Status(err) == http.StatusNotFound && path == "/vectors/delete" {
		s.wrote[ns], s.saw[ns] = 0, 0 // the namespace does not exist, so there is nothing to delete
		return nil
	}
	if err != nil {
		return err
	}
	n, err := strconv.ParseInt(head.Get("X-Pinecone-Request-Lsn"), 10, 64)
	if err != nil {
		return connect.Fatal(errors.New("Pinecone did not number a write, so nobody can tell when it is visible. Only serverless indexes are supported"))
	}
	s.wrote[ns] = max(s.wrote[ns], n)
	return nil
}

// settle waits until reads of a namespace show everything that was written to it.
func (s *store) settle(ctx context.Context, ns string) error {
	until, wait := time.Now().Add(visible), 100*time.Millisecond
	for s.saw[ns] < s.wrote[ns] {
		head, err := s.data.Do(ctx, http.MethodPost, "/query", nil, object{"namespace": ns, "vector": s.unit(), "topK": 1}, nil)
		if err != nil {
			return err
		}
		if n, err := strconv.ParseInt(head.Get("X-Pinecone-Max-Indexed-Lsn"), 10, 64); err == nil {
			s.saw[ns] = max(s.saw[ns], n)
		}
		if s.saw[ns] >= s.wrote[ns] {
			break
		}
		if time.Now().After(until) {
			return errors.New("Pinecone did not show the last changes in time")
		}
		if err := pause(ctx, wait); err != nil {
			return err
		}
		wait = min(wait*2, 3*time.Second)
	}
	return nil
}

// unit is a vector for records, which have no text. Pinecone refuses one with only zeros.
func (s *store) unit() []float32 {
	v := make([]float32, s.cfg.Dims)
	v[0] = 1
	return v
}
