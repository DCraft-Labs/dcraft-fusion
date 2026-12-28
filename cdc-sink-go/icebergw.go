package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"maps"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/rest"
	"github.com/apache/iceberg-go/table"
)

// Writer writes one connection's tables to its destination.
type Writer struct {
	cfg     Config
	cp      *controlPlane
	conn    string
	tokens  *tokenKey // for the mask token
	schemas *schemas
	buckets int
	rowsBS  int
	seal    *sealing // for tables with encrypted columns

	mu        sync.Mutex // guards everything below (Prepare runs concurrently, Commit is serialized per connection)
	cat       catalog.Catalog
	settings  Settings
	version   int // table format for new tables
	tables    map[string]*table.Table
	srcSch    map[string]*arrow.Schema // transform input schemas, by table and schema_id
	createdBy map[string]*loadID       // the load during which this process created a table
	applied   map[string]bool          // declared schemas the table already has, by table and schema_id
	vectors   map[string]*vectorTable  // v3 tables; only the committer uses it
	step      *oneStep                 // set while a step is staged; only the committer uses it
	noOneStep bool                     // the catalog has no commit for several tables
}

func NewWriter(ctx context.Context, cfg Config, cp *controlPlane, conn string) (*Writer, error) {
	w := &Writer{cfg: cfg, cp: cp, conn: conn, tokens: newTokenKey(cp, conn), schemas: &schemas{cp: cp, byID: map[int64][]SourceColumn{}},
		buckets: cfg.Buckets, rowsBS: 20000, srcSch: map[string]*arrow.Schema{}, applied: map[string]bool{}, createdBy: map[string]*loadID{},
		vectors: map[string]*vectorTable{}}
	return w, w.Reopen(ctx)
}

// Reopen asks for the destination settings again and connects anew: a password may have changed.
func (w *Writer) Reopen(ctx context.Context) error {
	s, err := loadSettings(ctx, w.cfg, w.cp, w.conn)
	if err != nil {
		return err
	}
	cat, err := OpenCatalog(ctx, s)
	if err != nil {
		return fmt.Errorf("open %s: %w", s, err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cat, w.settings, w.version, w.tables, w.noOneStep = cat, s, s.newTableVersion(), map[string]*table.Table{}, false
	return nil
}

func (w *Writer) catalog() catalog.Catalog {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cat
}

func seqRecords(recs []arrow.RecordBatch) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		for _, r := range recs {
			if !yield(r, nil) {
				return
			}
		}
	}
}

var (
	errNothingToDo = errors.New("table does not exist and the batch has nothing to create it from")
	errNoTable     = errors.New("table does not exist")
)

// loadOrCreate loads ns.name, creating it (namespace + schema + bucket(partCol) partitioning) when it does not exist.
// mk builds the schema lazily; it is only called for creation and may return errNothingToDo. Without mk a missing
// table is errNoTable.
func (w *Writer) loadOrCreate(ctx context.Context, ns, name string, mk func() (*iceberg.Schema, error), partCol string) (*table.Table, error) {
	key := ns + "." + name
	w.mu.Lock()
	defer w.mu.Unlock() // also serializes creation, so concurrent workers cannot race to create the same table
	if t, ok := w.tables[key]; ok {
		return t, nil
	}
	t, err := w.cat.LoadTable(ctx, table.Identifier{ns, name})
	switch {
	case err == nil:
	case !errors.Is(err, catalog.ErrNoSuchTable) && !errors.Is(err, catalog.ErrNoSuchNamespace):
		return nil, fmt.Errorf("load table %s: %w", key, err)
	case mk == nil:
		return nil, errNoTable
	default:
		sc, err := mk()
		if err != nil {
			return nil, err
		}
		if t, err = w.create(ctx, ns, name, sc, partCol); err != nil {
			delete(w.createdBy, key)
			return nil, err
		}
	}
	if w.settings.onlyVectors() && t.Metadata().FormatVersion() < 3 {
		return nil, fmt.Errorf("%s has format 2, in which Unity Catalog does not let us change rows: upgrade it to format 3 in Databricks", key)
	}
	w.tables[key] = t
	return t, nil
}

// create makes a new table in the format the destination asks for. A catalog that refuses v3 gets v2 from then on.
// Tables that already exist are never upgraded here; that is the upkeep job upgrade_v3.
func (w *Writer) create(ctx context.Context, ns, name string, sc *iceberg.Schema, partCol string) (*table.Table, error) {
	ident := table.Identifier{ns, name}
	if err := w.cat.CreateNamespace(ctx, table.Identifier{ns}, nil); err != nil && !errors.Is(err, catalog.ErrNamespaceAlreadyExists) {
		log.Printf("create namespace %s: %v", ns, err) // often not allowed and not needed; creating the table decides
	}
	props := iceberg.Properties{}
	if !w.settings.onlyVectors() {
		maps.Copy(props, w.settings.TableProperties)
		props["write.parquet.compression-codec"] = cmp.Or(w.settings.Compression, "zstd")
	}
	for _, kv := range strings.Split(os.Getenv("SINK_TABLE_PROPS"), ",") { // e.g. write.parquet.compression-codec=snappy
		if k, v, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && k != "format-version" {
			props[k] = v
		}
	}
	for {
		props["format-version"] = strconv.Itoa(w.version)
		opts := []catalog.CreateTableOpt{catalog.WithProperties(props)}
		if f, ok := sc.FindFieldByName(partCol); ok && w.buckets > 0 && partCol != "" && !w.settings.onlyVectors() {
			spec := iceberg.NewPartitionSpec(iceberg.PartitionField{SourceIDs: []int{f.ID}, FieldID: 1000, Name: partCol + "_bucket", Transform: iceberg.BucketTransform{NumBuckets: w.buckets}})
			opts = append(opts, catalog.WithPartitionSpec(&spec))
		}
		t, err := w.cat.CreateTable(ctx, ident, sc, opts...)
		if err == nil {
			if v := t.Metadata().FormatVersion(); v != w.version {
				log.Printf("%s.%s: asked for format v%d, the catalog made v%d", ns, name, w.version, v)
			}
			return t, nil
		}
		if t, lerr := w.cat.LoadTable(ctx, ident); lerr == nil { // lost a creation race with another sink
			delete(w.createdBy, ns+"."+name)
			return t, nil
		}
		// Older servers answer a format they do not know with 400, 500 or 501, so any answer but "not allowed" and
		// "not now" counts. When that was wrong, the table is a v2 table, which every reader can use.
		if w.version < 3 || w.settings.onlyVectors() || !errors.Is(err, rest.ErrRESTError) || errors.Is(err, rest.ErrUnauthorized) || errors.Is(err, rest.ErrForbidden) ||
			errors.Is(err, rest.ErrAuthorizationExpired) || errors.Is(err, rest.ErrOAuthError) || errors.Is(err, rest.ErrServiceUnavailable) {
			return nil, fmt.Errorf("create table %s.%s: %w", ns, name, err)
		}
		log.Printf("%s refuses format v3 (%v): creating tables as v2", w.settings, err)
		w.version = 2
	}
}

func (w *Writer) forget(ns, name string) {
	w.mu.Lock()
	delete(w.tables, ns+"."+name)
	w.mu.Unlock()
}

// forgetTables makes the next step load every table again, with fresh metadata and fresh storage credentials.
func (w *Writer) forgetTables() {
	w.mu.Lock()
	clear(w.tables)
	w.mu.Unlock()
}

// summary is what every commit records about where the source was (contract/README.md, section 2). at.Pos is the
// newest safe_pos: every change up to it is in the table once this commit is done.
func (w *Writer) summary(t *table.Table, at Mark) iceberg.Properties {
	props := iceberg.Properties{"cdc.sink": "cdc-sink-go", "cdc.connection": w.conn}
	if _, before, open := reloadMark(t.Properties()); open && w.alone(t, before) {
		props[reloadProperty] = fmt.Sprintf("%d %s", before, w.conn)
	}
	if at.Pos != (Pos{}) {
		props["cdc.epoch"] = strconv.FormatUint(at.Epoch, 10)
		props["cdc.safe_pos"] = fmt.Sprintf("[%d,%d,%d]", at.Pos[0], at.Pos[1], at.Pos[2])
		props["cdc.ts"] = strconv.FormatInt(at.TS, 10)
	}
	return props
}

// Commit publishes a prepared batch as ONE atomic snapshot (rows + deletes), after a snapshot that empties
// the table when the source was truncated. Commits of a connection must be called in stream order: equality deletes
// only apply to data of lower sequence numbers.
func (w *Writer) Commit(ctx context.Context, p *Prepared, at Mark) (time.Duration, error) {
	var took time.Duration
	if p.Of != "" {
		return w.commitChanges(ctx, p, at)
	}
	if p.Truncate {
		d, err := w.commit(ctx, p, func(t *table.Table, tx *table.Transaction) error {
			if t.CurrentSnapshot() == nil {
				return errNothingToDo
			}
			return tx.Delete(ctx, iceberg.AlwaysTrue{}, w.summary(t, at)) // drops whole files, reads none
		})
		if took += d; err != nil {
			return took, fmt.Errorf("empty the table: %w", err)
		}
	}
	if p.Changed != nil {
		d, err := w.commitVectors(ctx, p, at)
		return took + d, err
	}
	if len(p.DataFs) == 0 && len(p.EqFs) == 0 && len(p.Fresh) == 0 {
		return took, nil
	}
	d, err := w.commit(ctx, p, func(t *table.Table, tx *table.Transaction) error {
		return tx.NewRowDelta(w.summary(t, at)).AddRows(p.DataFs...).AddDeletes(p.EqFs...).AddDeletes(p.Fresh...).Commit(ctx)
	})
	return took + d, err
}

// lostRace: somebody else committed first and nothing was written. iceberg-go calls it "diverged" where the catalog
// (Nessie) does not show that the newest snapshot follows from the one we started with.
func lostRace(err error) bool {
	return errors.Is(err, table.ErrCommitFailed) || errors.Is(err, table.ErrCommitDiverged)
}

// keep notes the newest state of a table.
func (w *Writer) keep(key string, t *table.Table) {
	if w.step != nil {
		w.step.tables[key] = t
		return
	}
	w.mu.Lock()
	w.tables[key] = t
	w.mu.Unlock()
}

// commit stages and commits. When another writer (upkeep, privacy) committed first, it does so again on the reloaded
// table with the same files.
func (w *Writer) commit(ctx context.Context, p *Prepared, stage func(*table.Table, *table.Transaction) error) (time.Duration, error) {
	t0 := time.Now()
	for attempt := 0; ; attempt++ {
		t, err := w.loadOrCreate(ctx, p.NS, p.Name, nil, "")
		if err != nil {
			return time.Since(t0), err
		}
		if w.step != nil {
			t = w.step.see(p.NS+"."+p.Name, t)
		}
		tx := t.NewTransaction()
		var nt *table.Table
		if err = stage(t, tx); err == nil {
			nt, err = tx.Commit(ctx)
		} else if errors.Is(err, errNothingToDo) {
			return time.Since(t0), nil
		}
		if nt != nil {
			if err != nil {
				log.Printf("%s.%s: clean-up after a commit: %v", p.NS, p.Name, err)
			}
			w.keep(p.NS+"."+p.Name, nt)
			return time.Since(t0), nil
		}
		w.forget(p.NS, p.Name)
		if attempt >= 9 || !lostRace(err) {
			return time.Since(t0), fmt.Errorf("commit: %w", err)
		}
		time.Sleep(rand.N(time.Duration(attempt+1) * 20 * time.Millisecond))
	}
}
