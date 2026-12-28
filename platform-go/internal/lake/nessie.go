package lake

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/netguard"
	"dcraft/platform/internal/worker"
)

// Nessie reads branches, tags and commits through Nessie's own API (v2). The Iceberg API shows only
// the version of a table on one branch.
type Nessie struct {
	api, token string
	branch     string // empty for the server's default branch
}

var nessieHTTP = &http.Client{Timeout: time.Minute, Transport: netguard.Transport(), CheckRedirect: netguard.NoRedirects}

// NessieRef is a branch or tag, and the commit it points to.
type NessieRef struct{ Name, Hash string }

// NessieTable is a table on a branch or tag.
type NessieTable struct {
	Name     []string
	ID       string
	Metadata string // place of its metadata file
}

// Nessie takes the Iceberg address the control plane builds: <server>/iceberg/ or <server>/iceberg/<branch>/.
func (s Settings) Nessie() (*Nessie, error) {
	at := strings.LastIndex(s.URI, "/iceberg/")
	if at < 0 {
		return nil, worker.Permanent(errors.New("the Nessie address has no /iceberg/ part, so its branches cannot be read"))
	}
	if s.Properties["credential"] != "" {
		return nil, worker.Permanent(errors.New("this Nessie server is opened with a client ID and secret. Its branches can only be read with a token, so nothing is deleted"))
	}
	branch, err := url.PathUnescape(strings.Trim(s.URI[at+len("/iceberg/"):], "/"))
	if err != nil {
		return nil, worker.Permanent(errors.New("the branch in the Nessie address cannot be read"))
	}
	return &Nessie{api: s.URI[:at] + "/api/v2/trees", branch: branch, token: s.Properties["token"]}, nil
}

func (n *Nessie) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.api+path, nil)
	if err != nil {
		return worker.Permanent(errors.New("the Nessie address cannot be used"))
	}
	req.Header.Set("Accept", "application/json")
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	res, err := nessieHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("ask Nessie for its branches: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("Nessie answered %s when asked for its branches", res.Status)
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return fmt.Errorf("read Nessie's answer: %w", err)
	}
	return nil
}

// pages asks until the server says that there is no more. An answer that does not say so is an error:
// a list that is not whole must never look whole.
func (n *Nessie) pages(ctx context.Context, path string, page func(raw json.RawMessage) (more *bool, token string, stop bool, err error)) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	at := ""
	for {
		var raw json.RawMessage
		where := path
		if at != "" {
			where += sep + "page-token=" + url.QueryEscape(at)
		}
		if err := n.get(ctx, where, &raw); err != nil {
			return err
		}
		more, token, stop, err := page(raw)
		if err != nil || stop {
			return err
		}
		if more == nil {
			return errors.New("Nessie did not say whether its list is complete")
		}
		if !*more {
			return nil
		}
		if token == "" || token == at {
			return errors.New("Nessie did not give the rest of its list")
		}
		at = token
	}
}

// Branch is the branch this destination works on.
func (n *Nessie) Branch(ctx context.Context) (string, error) {
	if n.branch != "" {
		return n.branch, nil
	}
	var in struct {
		Reference struct {
			Name string `json:"name"`
		} `json:"reference"`
	}
	if err := n.get(ctx, "/-", &in); err != nil {
		return "", err
	}
	if in.Reference.Name == "" {
		return "", errors.New("Nessie did not name its default branch")
	}
	return in.Reference.Name, nil
}

// Refs lists every branch and tag.
func (n *Nessie) Refs(ctx context.Context) (refs []NessieRef, err error) {
	err = n.pages(ctx, "", func(raw json.RawMessage) (*bool, string, bool, error) {
		var in struct {
			More       *bool  `json:"hasMore"`
			Token      string `json:"token"`
			References []struct {
				Name string `json:"name"`
				Hash string `json:"hash"`
			} `json:"references"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, "", false, fmt.Errorf("read Nessie's branches: %w", err)
		}
		for _, r := range in.References {
			if r.Name == "" || r.Hash == "" {
				return nil, "", false, errors.New("Nessie listed a branch without its name or commit")
			}
			refs = append(refs, NessieRef(r))
		}
		return in.More, in.Token, false, nil
	})
	if err == nil && len(refs) == 0 {
		err = errors.New("Nessie listed no branches")
	}
	return refs, err
}

func (r NessieRef) path() string { return "/" + url.PathEscape(r.Name) + "@" + r.Hash }

type nessieContent struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	Metadata string `json:"metadataLocation"`
}

// Tables lists the tables that a branch or tag shows.
func (n *Nessie) Tables(ctx context.Context, ref NessieRef) (out []NessieTable, err error) {
	err = n.pages(ctx, ref.path()+"/entries?content=true", func(raw json.RawMessage) (*bool, string, bool, error) {
		var in struct {
			More    *bool  `json:"hasMore"`
			Token   string `json:"token"`
			Entries []struct {
				Type string `json:"type"`
				Name struct {
					Elements []string `json:"elements"`
				} `json:"name"`
				ID      string        `json:"contentId"`
				Content nessieContent `json:"content"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, "", false, fmt.Errorf("read Nessie's tables: %w", err)
		}
		for _, e := range in.Entries {
			if e.Type != "ICEBERG_TABLE" {
				continue
			}
			if e.ID == "" || e.Content.Metadata == "" || len(e.Name.Elements) == 0 {
				return nil, "", false, fmt.Errorf("Nessie listed a table on %s without its id, name or place", ref.Name)
			}
			out = append(out, NessieTable{Name: e.Name.Elements, ID: e.ID, Metadata: e.Content.Metadata})
		}
		return in.More, in.Token, false, nil
	})
	return out, err
}

// NessieHistory knows which metadata files recent commits name, over all tables, branches and tags. Reading
// the commits of a busy server takes long, so it is kept and later calls read only what is new. It holds
// 8 bytes per commit and per name; two names with the same number only make us keep a file too many.
type NessieHistory struct {
	Slack time.Duration // the server's clock may differ this much from ours; an hour when it is not set

	mu    sync.Mutex
	known map[string]*nessieLog
}

type nessieLog struct {
	since   time.Time
	made    time.Time
	commits map[uint64]struct{}
	names   map[uint64]struct{}
}

var nessieSeed = maphash.MakeSeed()

func short(s string) uint64 { return maphash.String(nessieSeed, s) }

const (
	historyLife = 12 * time.Hour // then it is read again from the start, which also forgets what is old
	historyPage = 1000
)

// Named returns a function that tells whether a commit since that time names a metadata file (as Place gives it).
func (h *NessieHistory) Named(ctx context.Context, n *Nessie, refs []NessieRef, since time.Time) (func(place string) bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	log := h.known[n.api]
	if log == nil || since.Before(log.since) || time.Since(log.made) > historyLife {
		log = &nessieLog{since: since.Add(-cmp.Or(h.Slack, time.Hour)), made: time.Now(), commits: map[uint64]struct{}{}, names: map[uint64]struct{}{}}
	}
	for _, ref := range refs {
		if err := n.follow(ctx, ref, log); err != nil {
			delete(h.known, n.api) // read halfway: commits it seems to know may have parents it does not
			return nil, err
		}
	}
	if h.known == nil {
		h.known = map[string]*nessieLog{}
	}
	h.known[n.api] = log
	return func(place string) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, ok := log.names[short(place)]
		return ok
	}, nil
}

// follow reads the commits of a branch, newest first, until one that is known or too old.
func (n *Nessie) follow(ctx context.Context, ref NessieRef, log *nessieLog) error {
	if _, ok := log.commits[short(ref.Hash)]; ok {
		return nil
	}
	return n.pages(ctx, fmt.Sprintf("%s/history?fetch=ALL&max-records=%d", ref.path(), historyPage), func(raw json.RawMessage) (*bool, string, bool, error) {
		var in struct {
			More    *bool  `json:"hasMore"`
			Token   string `json:"token"`
			Entries []struct {
				Meta struct {
					Hash string    `json:"hash"`
					Time time.Time `json:"commitTime"`
				} `json:"commitMeta"`
				Operations *[]struct {
					Type    string        `json:"type"`
					Content nessieContent `json:"content"`
				} `json:"operations"`
			} `json:"logEntries"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, "", false, fmt.Errorf("read Nessie's commits: %w", err)
		}
		for _, e := range in.Entries {
			if e.Meta.Hash == "" || e.Meta.Time.IsZero() {
				return nil, "", false, fmt.Errorf("Nessie listed a commit on %s without its time or changes", ref.Name)
			}
			at := short(e.Meta.Hash)
			if _, ok := log.commits[at]; ok || e.Meta.Time.Before(log.since) {
				return nil, "", true, nil
			}
			if e.Operations != nil {
				for _, op := range *e.Operations {
					if op.Content.Metadata != "" {
						log.names[short(Place(op.Content.Metadata))] = struct{}{}
					}
				}
			}
			log.commits[at] = struct{}{}
		}
		return in.More, in.Token, false, nil
	})
}

// Place is a file's address without the scheme: s3, s3a and s3n name the same file.
func Place(p string) string {
	if _, rest, ok := strings.Cut(p, "://"); ok {
		p = rest
	}
	p = strings.TrimPrefix(p, "file:")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return strings.TrimPrefix(p, "/")
}
