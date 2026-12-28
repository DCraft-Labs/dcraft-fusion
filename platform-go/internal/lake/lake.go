// Package lake opens Iceberg catalogs (Nessie, Polaris, Glue) and tables for the other packages.
package lake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/worker"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
)

// ErrNoTable means the catalog is reachable and does not have the table.
var ErrNoTable = errors.New("table is not in the lake")

// settingsAge is how long settings are reused. Changed passwords take effect after it.
const settingsAge = 5 * time.Minute

// Lake opens tables by destination. It is safe for concurrent use.
type Lake struct {
	cp   *cp.Client
	mu   sync.Mutex
	open map[string]*opened
}

type opened struct {
	settings Settings
	cat      catalog.Catalog
	at       time.Time
}

func New(c *cp.Client) *Lake { return &Lake{cp: c, open: map[string]*opened{}} }

// Table is one lake table and the way back to its catalog.
type Table struct {
	*table.Table
	Settings Settings
	// OnRemove, when set, is called for every file that a commit's clean-up deletes. Calls may overlap.
	OnRemove func(path string)
	cat      catalog.Catalog
	cache    *metaCache
}

// Catalog returns the destination's catalog and settings.
func (l *Lake) Catalog(ctx context.Context, destinationID string) (catalog.Catalog, Settings, error) {
	if destinationID == "" {
		return nil, Settings{}, worker.Permanent(errors.New("no destination_id: it is not known where this table lives"))
	}
	l.mu.Lock()
	o := l.open[destinationID]
	l.mu.Unlock()
	if o != nil && time.Since(o.at) < settingsAge {
		return o.cat, o.settings, nil
	}
	s, code, err := fetchSettings(ctx, l.cp, destinationID)
	if err != nil {
		if code == http.StatusNotFound || code == http.StatusUnprocessableEntity {
			err = worker.Permanent(err)
		}
		return nil, Settings{}, err
	}
	cat, err := OpenCatalog(ctx, s)
	if err != nil {
		return nil, Settings{}, fmt.Errorf("open %s: %w", s, err)
	}
	if s.Warning != "" {
		slog.Warn("storage keys are missing", "destination", s.DestinationID, "why", s.Warning)
	}
	// The replaced catalog is not closed: a running job may still use it.
	l.mu.Lock()
	l.open[destinationID] = &opened{settings: s, cat: cat, at: time.Now()}
	l.mu.Unlock()
	return cat, s, nil
}

// Table loads "schema.table" as it is now.
func (l *Lake) Table(ctx context.Context, destinationID, tableRef string) (*Table, error) {
	cat, s, err := l.Catalog(ctx, destinationID)
	if err != nil {
		return nil, err
	}
	schema, name, ok := strings.Cut(tableRef, ".")
	if !ok || schema == "" || name == "" {
		return nil, worker.Permanent(fmt.Errorf("table_ref %q is not schema.table", tableRef))
	}
	t, err := cat.LoadTable(ctx, table.Identifier{schema, name})
	if errors.Is(err, catalog.ErrNoSuchTable) || errors.Is(err, catalog.ErrNoSuchNamespace) {
		// table_ref is lower case; the lake may have kept the source's spelling.
		var id table.Identifier
		if id, err = findIgnoringCase(ctx, cat, schema, name); err == nil {
			t, err = cat.LoadTable(ctx, id)
		}
	}
	if err != nil {
		if s.Warning != "" {
			err = fmt.Errorf("%w. %s", err, s.Warning)
		}
		return nil, fmt.Errorf("load %s: %w", tableRef, err)
	}
	return NewTable(cat, t, s), nil
}

// NewTable joins a loaded table with the catalog it came from.
func NewTable(cat catalog.Catalog, t *table.Table, s Settings) *Table {
	return &Table{Table: t, Settings: s, cat: cat, cache: &metaCache{files: map[string][]byte{}}}
}

// Catalog returns the catalog the table came from, for commits that need more than Commit offers.
func (t *Table) Catalog() catalog.Catalog { return t.cat }

// ForJob loads the table a job is about.
func (l *Lake) ForJob(ctx context.Context, job *contract.Job) (*Table, error) {
	if job.TableRef == nil || job.DestinationID == nil {
		return nil, worker.Permanent(errors.New("the job names no table or destination"))
	}
	t, err := l.Table(ctx, *job.DestinationID, *job.TableRef)
	if errors.Is(err, ErrNoTable) {
		return nil, worker.Permanent(err)
	}
	return t, err
}

func findIgnoringCase(ctx context.Context, cat catalog.Catalog, schema, name string) (table.Identifier, error) {
	namespaces, err := cat.ListNamespaces(ctx, nil)
	if err != nil {
		return nil, err
	}
	var found table.Identifier
	for _, ns := range namespaces {
		if len(ns) != 1 || !strings.EqualFold(ns[0], schema) {
			continue
		}
		for id, err := range cat.ListTables(ctx, ns) {
			if err != nil {
				return nil, err
			}
			if !strings.EqualFold(id[len(id)-1], name) {
				continue
			}
			if found != nil {
				return nil, worker.Permanent(fmt.Errorf("%s.%s matches two tables that differ only in upper and lower case", schema, name))
			}
			found = id
		}
	}
	if found == nil {
		return nil, ErrNoTable
	}
	return found, nil
}

// Reload returns the table as it is now.
func (t *Table) Reload(ctx context.Context) (*Table, error) {
	fresh, err := t.cat.LoadTable(ctx, t.Identifier())
	if err != nil {
		return nil, fmt.Errorf("reload %s: %w", strings.Join(t.Identifier(), "."), err)
	}
	out := *t
	out.Table = fresh
	return &out, nil
}

// Summary marks a snapshot as ours, so the sink's own position keys are never confused with it.
func Summary(job *contract.Job) iceberg.Properties {
	return iceberg.Properties{"dcraft.job": job.ID, "dcraft.job-kind": job.Kind}
}
