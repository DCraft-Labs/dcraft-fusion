package erase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/worker"
)

const nessieTime = 20 * time.Second

var nessieHTTP = &http.Client{Timeout: nessieTime}

// refuseNessieRefs stops when another Nessie branch or tag may use this table's files. The Iceberg
// API shows only the version on our branch, so we could not see what the others still hold, and
// deleting old files could break them. It returns how many others were looked at.
func (t *task) refuseNessieRefs(ctx context.Context) (int, error) {
	if t.table.Settings.Catalog != "nessie" {
		return 0, nil
	}
	n, err := newNessie(t.table.Settings.URI, t.table.Settings.Properties)
	if err != nil {
		return 0, err
	}
	folder := strings.TrimRight(key(t.table.Metadata().Location()), "/")
	if folder == "" || folder == "." {
		return 0, worker.Permanent(errors.New("the table has no folder of its own, so other Nessie branches cannot be checked"))
	}
	ours, err := n.ourRef(ctx)
	if err != nil {
		return 0, err
	}
	refs, err := n.refs(ctx)
	if err != nil {
		return 0, err
	}
	if !slices.Contains(refs, ours) {
		return 0, fmt.Errorf("the Nessie server does not list branch %s", ours)
	}
	id := ""
	mine, err := n.entries(ctx, ours)
	if err != nil {
		return 0, err
	}
	for _, e := range mine {
		if slices.Equal(e.Name.Elements, t.table.Identifier()) {
			id = e.ContentID
		}
	}
	if id == "" {
		return 0, worker.Permanent(fmt.Errorf("the Nessie server does not list table %s on branch %s, so its other branches cannot be checked", strings.Join(t.table.Identifier(), "."), ours))
	}
	var others []string
	for _, ref := range refs {
		list := mine
		if ref != ours {
			if list, err = n.entries(ctx, ref); err != nil {
				return 0, err
			}
		}
		for _, e := range list {
			same := slices.Equal(e.Name.Elements, t.table.Identifier())
			if same && ref == ours {
				continue
			}
			// The id stays when a table is renamed. A table registered a second time gets a new one, but shares the folder.
			if same || e.ContentID == id || strings.HasPrefix(key(e.Content.MetadataLocation), folder+"/") {
				others = append(others, ref+" ("+strings.Join(e.Name.Elements, ".")+")")
			}
		}
	}
	if len(others) > 0 {
		return 0, worker.Permanent(fmt.Errorf("these Nessie branches or tags use the table too, maybe under another name, and may still hold the person: %s. Delete them, or drop the table there, and try again", strings.Join(others, ", ")))
	}
	return len(refs) - 1, nil
}

// nessie reads branches and tags through Nessie's own API.
type nessie struct {
	api, ref, token string // ref is empty for the server's default branch
}

// newNessie takes the Iceberg address the control plane builds: <server>/iceberg/ or <server>/iceberg/<branch>/.
func newNessie(uri string, props map[string]string) (*nessie, error) {
	at := strings.LastIndex(uri, "/iceberg/")
	if at < 0 {
		return nil, worker.Permanent(errors.New("the Nessie address has no /iceberg/ part, so its branches cannot be checked"))
	}
	if props["credential"] != "" {
		return nil, worker.Permanent(errors.New("this Nessie server needs a client ID and secret. Its branches can only be checked with a token, so nothing is erased"))
	}
	ref, err := url.PathUnescape(strings.Trim(uri[at+len("/iceberg/"):], "/"))
	if err != nil {
		return nil, worker.Permanent(errors.New("the branch in the Nessie address cannot be read"))
	}
	return &nessie{api: uri[:at] + "/api/v2/trees", ref: ref, token: props["token"]}, nil
}

func (n *nessie) get(ctx context.Context, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.api+path, nil)
	if err != nil {
		return 0, worker.Permanent(errors.New("the Nessie address cannot be used"))
	}
	req.Header.Set("Accept", "application/json")
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	res, err := nessieHTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("ask Nessie for its branches: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, fmt.Errorf("Nessie answered %s when asked for its branches", res.Status)
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return res.StatusCode, fmt.Errorf("read Nessie's answer: %w", err)
	}
	return res.StatusCode, nil
}

func (n *nessie) ourRef(ctx context.Context) (string, error) {
	if n.ref != "" {
		return n.ref, nil
	}
	var in struct {
		Reference struct {
			Name string `json:"name"`
		} `json:"reference"`
	}
	if _, err := n.get(ctx, "/-", &in); err != nil {
		return "", err
	}
	if in.Reference.Name == "" {
		return "", errors.New("Nessie did not name its default branch")
	}
	return in.Reference.Name, nil
}

func (n *nessie) refs(ctx context.Context) (names []string, err error) {
	page := ""
	for {
		var in struct {
			More       *bool  `json:"hasMore"`
			Token      string `json:"token"`
			References []struct {
				Name string `json:"name"`
			} `json:"references"`
		}
		if _, err := n.get(ctx, page, &in); err != nil {
			return nil, err
		}
		for _, r := range in.References {
			if r.Name == "" {
				return nil, errors.New("Nessie listed a branch without a name")
			}
			names = append(names, r.Name)
		}
		if in.More == nil || !*in.More {
			return names, nil
		}
		next := "?page-token=" + url.QueryEscape(in.Token)
		if in.Token == "" || next == page {
			return nil, errors.New("Nessie did not list all of its branches")
		}
		page = next
	}
}

// nessieEntry is a table, view or namespace on a branch.
type nessieEntry struct {
	Type string `json:"type"`
	Name struct {
		Elements []string `json:"elements"`
	} `json:"name"`
	ContentID string `json:"contentId"`
	Content   struct {
		MetadataLocation string `json:"metadataLocation"`
	} `json:"content"`
}

// entries lists the tables on a branch or tag.
func (n *nessie) entries(ctx context.Context, ref string) (out []nessieEntry, err error) {
	first := "/" + url.PathEscape(ref) + "/entries?content=true"
	page := first
	for {
		var in struct {
			More    *bool         `json:"hasMore"`
			Token   string        `json:"token"`
			Entries []nessieEntry `json:"entries"`
		}
		if _, err := n.get(ctx, page, &in); err != nil {
			return nil, err
		}
		for _, e := range in.Entries {
			if e.Type != "ICEBERG_TABLE" {
				continue
			}
			if e.ContentID == "" || e.Content.MetadataLocation == "" || len(e.Name.Elements) == 0 {
				return nil, fmt.Errorf("Nessie listed a table on %s without its id, name or place", ref)
			}
			out = append(out, e)
		}
		if in.More == nil || !*in.More {
			return out, nil
		}
		next := first + "&page-token=" + url.QueryEscape(in.Token)
		if in.Token == "" || next == page {
			return nil, fmt.Errorf("Nessie did not list all tables on %s", ref)
		}
		page = next
	}
}
