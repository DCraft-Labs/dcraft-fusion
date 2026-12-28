package cost

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

const (
	terabyte    = 1e12
	maxStatsAge = 7 * 24 * time.Hour
	maxCached   = 2000
)

// options are the cost module's settings, as the console saves them:
//
//	{"engines": {"trino": {"usd_per_tb": 5, "lake_catalogs": ["iceberg"], "default_schema": "lake"}}}
//
// usd_per_tb is the price of reading 10^12 bytes, or 2^40 for BigQuery. Without it there is no USD figure.
type options struct {
	Engines map[string]engineOptions `json:"engines"`
}

type engineOptions struct {
	USDPerTB *float64 `json:"usd_per_tb"`
	// Of language models, named "model:<name>" here.
	USDPerMillionInput  *float64 `json:"usd_per_million_input"`
	USDPerMillionCached *float64 `json:"usd_per_million_cached"`
	USDPerMillionOutput *float64 `json:"usd_per_million_output"`
	// LakeCatalogs are the catalogs through which this engine sees our lake. A table in any
	// other catalog is not ours. Empty means that every catalog is taken to be the lake.
	LakeCatalogs  []string `json:"lake_catalogs"`
	DefaultSchema string   `json:"default_schema"` // for tables named without a schema
}

// TableRead is what one statement reads from one table.
type TableRead struct {
	Table           string `json:"table"`
	Known           bool   `json:"known"` // we have statistics
	Bytes           int64  `json:"bytes"`
	TableBytes      int64  `json:"table_bytes"`
	AllColumns      bool   `json:"all_columns"`
	Columns         int    `json:"columns"`
	TableColumns    int    `json:"table_columns"`
	ColumnBytes     int64  `json:"column_bytes"` // size of the columns read, all partitions
	Filtered        bool   `json:"filtered"`
	Partitioned     bool   `json:"partitioned"`
	PartitionFilter bool   `json:"partition_filter"`
	Times           int    `json:"times"`
	Sure            bool   `json:"sure"` // Bytes is not just an upper limit or a guess

	partitions []string
}

// Estimate is the answer for one statement. Bytes is nil when nothing is known.
type Estimate struct {
	Bytes      *int64   `json:"bytes"`
	USD        *float64 `json:"usd"`
	Confidence string   `json:"confidence"` // high | low
	Tables     []string `json:"tables"`
	Reasons    []string `json:"reasons"`

	Reads []TableRead `json:"-"`
	Joins int         `json:"-"`
	clear bool        // every part of the statement was understood
	print func() string
}

// trivial queries read no table, such as SELECT 1 of a connection pool.
func (e *Estimate) trivial() bool { return e.clear && len(e.Reads) == 0 }

// bounded reports whether Bytes is at least the most the query can read.
func (e *Estimate) bounded() bool {
	return e.clear && e.Bytes != nil && !slices.ContainsFunc(e.Reads, func(r TableRead) bool { return !r.Known })
}

func (e *Estimate) sure() bool { return e.Confidence == "high" }

func (e *Estimate) guess(format string, args ...any) {
	e.Confidence = "low"
	e.because(format, args...)
}

func (e *Estimate) because(format string, args ...any) {
	if s := fmt.Sprintf(format, args...); !slices.Contains(e.Reasons, s) {
		e.Reasons = append(e.Reasons, s)
	}
}

// estimator works on one set of rules at a time and remembers its answers, because the
// guard, every cost rule and the budget ask about the same query.
type estimator struct {
	mu     sync.Mutex
	state  *policy.State
	sizes  *partitionSizes
	opts   options
	cached map[string]*Estimate
}

func (es *estimator) estimate(state *policy.State, engine, sql string) *Estimate {
	today := time.Now().UTC().Format(time.DateOnly)
	key := today + "\x00" + engine + "\x00" + sql
	sizes := partitions.tables.Load()
	es.mu.Lock()
	if es.state != state || es.sizes != sizes {
		es.state, es.sizes, es.opts, es.cached = state, sizes, readOptions(state), map[string]*Estimate{}
	}
	opts, found := es.opts, es.cached[key]
	es.mu.Unlock()
	if found != nil {
		return found
	}
	est := estimate(state, *sizes, opts.of(engine), engine, sql, today)
	est.print = sync.OnceValue(func() string {
		tokens, _ := tokenize(sql, syntaxOf(engine))
		_, print := shapeOf(tokens)
		return print
	})
	es.mu.Lock()
	if es.state == state && es.sizes == sizes && len(sql) < 64<<10 {
		if len(es.cached) >= maxCached {
			clear(es.cached)
		}
		es.cached[key] = est
	}
	es.mu.Unlock()
	return est
}

func readOptions(state *policy.State) (o options) {
	raw := state.Options[contract.ModuleCost]
	if len(raw) > 0 && json.Unmarshal(raw, &o) != nil {
		return options{}
	}
	return o
}

func (o options) of(engine string) engineOptions {
	for name, e := range o.Engines {
		if strings.EqualFold(name, engine) {
			return e
		}
	}
	return engineOptions{}
}

// tableName turns a name in a query into our "schema.table". ok is false when the table
// cannot be one of ours.
func (o engineOptions) tableName(ref []string) (name string, ok bool) {
	switch len(ref) {
	case 1:
		if o.DefaultSchema == "" {
			return ref[0], false
		}
		return strings.ToLower(o.DefaultSchema) + "." + ref[0], true
	case 2:
		return ref[0] + "." + ref[1], true
	case 3:
		ours := len(o.LakeCatalogs) == 0 ||
			slices.ContainsFunc(o.LakeCatalogs, func(c string) bool { return strings.EqualFold(c, ref[0]) })
		if ours {
			return ref[1] + "." + ref[2], true
		}
	}
	return strings.Join(ref, "."), false
}

// columnSize adds up a column with everything nested in it. ok is false for an unknown one.
func columnSize(st *contract.TableStats, name string) (size int64, ok bool) {
	if size, ok = st.ColumnBytes[name]; ok {
		return size, true
	}
	for c, n := range st.ColumnBytes {
		if c = strings.ToLower(c); c == name || strings.HasPrefix(c, name+".") {
			size, ok = size+n, true
		}
	}
	return size, ok
}

func estimate(state *policy.State, sizes partitionSizes, opts engineOptions, engine, sql, today string) *Estimate {
	est := &Estimate{Confidence: "high", Tables: []string{}, Reasons: []string{}}
	tokens, closed := tokenize(sql, syntaxOf(engine))
	stats := func(ref []string) (string, *contract.TableStats) {
		name, ours := opts.tableName(ref)
		if !ours {
			return name, nil
		}
		return name, state.Tables[name].Stats
	}
	columns := func(ref []string) (bool, func(string) bool) {
		_, st := stats(ref)
		if st == nil || len(st.ColumnBytes) == 0 {
			return false, nil
		}
		return true, func(c string) bool { _, ok := columnSize(st, c); return ok }
	}
	// Trino and Athena run a WITH query again for every place that uses it.
	each := engine == "trino" || engine == "athena"
	a, err := analyze(tokens, closed, each, func() string { return today }, columns)
	if err != nil {
		est.guess("the query could not be read: %s", err)
		return est
	}
	est.Joins, est.clear = a.Joins, len(a.Notes) == 0
	var total int64
	if a.None != "" {
		est.because("%s", a.None)
	}
	for _, note := range a.Notes {
		est.guess("%s", note)
	}
	unknown, tables := 0, 0
	for _, sc := range a.Scans {
		if slices.Contains(sc.Ref[:len(sc.Ref)-1], "information_schema") {
			continue
		}
		tables++
		name, st := stats(sc.Ref)
		read := est.read(name, st, sizes[name], sc)
		if !read.Known {
			unknown++
		}
		total += read.Bytes
		est.add(read)
	}
	if unknown == tables && !est.sure() { // not one table we know
		return est
	}
	est.Bytes = &total
	if opts.USDPerTB != nil {
		per := float64(terabyte)
		if engine == "bigquery" { // sold by the TiB
			per = 1 << 40
		}
		usd := float64(total) / per * *opts.USDPerTB
		est.USD = &usd
	} else {
		est.because("no price is set for %s, so there is no USD figure", orAny(engine))
	}
	return est
}

func orAny(engine string) string {
	if engine == "" {
		return "an unnamed engine"
	}
	return engine
}

// read estimates one scan and says how far it can be trusted.
func (e *Estimate) read(name string, st *contract.TableStats, sizes *tablePartitions, sc *Scan) TableRead {
	out := TableRead{Table: name, AllColumns: sc.all, Filtered: len(sc.filtered) > 0, Times: 1}
	if st == nil || st.Bytes == nil {
		e.guess("there are no statistics for %s", name)
		return out
	}
	out.Known, out.Sure, out.TableBytes, out.TableColumns = true, true, *st.Bytes, len(st.ColumnBytes)
	doubt := func(format string, args ...any) {
		out.Sure = false
		e.guess(format, args...)
	}
	for _, c := range slices.Sorted(maps.Keys(partitionColumns(st))) {
		out.Partitioned = true
		out.partitions = append(out.partitions, c)
		out.PartitionFilter = out.PartitionFilter || sc.filtered[c]
	}
	out.ColumnBytes, out.Columns = columnBytes(st, sc)
	if len(st.ColumnBytes) == 0 && !sc.all {
		doubt("column sizes of %s are not known; its full size is used", name)
	}
	p := prune(st, sizes, sc.filters)
	out.Bytes = int64(float64(out.ColumnBytes) * p.share)
	if !p.sure {
		doubt("%s: %s", name, p.why)
	} else if p.all > 0 {
		e.because("%s: reads %d of %d partitions", name, p.read, p.all)
	}
	if p.sure && p.all > 1 && p.read == p.all { // such as day >= '1900-01-01'
		out.PartitionFilter = false
	}
	if sc.partial {
		doubt("%s: LIMIT or sampling can stop the read early; this is the most it can read", name)
	}
	if age := time.Since(st.MeasuredAt); age > maxStatsAge {
		doubt("%s was last measured %d days ago", name, int(age.Hours()/24))
	}
	switch {
	case out.Bytes == 0 && out.Columns == 0 && len(st.ColumnBytes) > 0:
		e.because("%s: only counts rows, which needs no column data", name)
	case sc.all:
		e.because("%s: reads every column", name)
	case len(st.ColumnBytes) > 0:
		e.because("%s: reads %d of %d columns", name, out.Columns, out.TableColumns)
	}
	return out
}

func columnBytes(st *contract.TableStats, sc *Scan) (size int64, count int) {
	if sc.all || len(st.ColumnBytes) == 0 {
		return *st.Bytes, len(st.ColumnBytes)
	}
	var except []string
	for n := range sc.names {
		if strings.HasPrefix(n, "-") && !sc.names[n[1:]] {
			except = append(except, n[1:])
		}
	}
	if len(except) > 0 { // SELECT * EXCLUDE (...)
		size, count = *st.Bytes, len(st.ColumnBytes)
		for _, n := range except {
			if b, ok := columnSize(st, n); ok {
				size, count = size-b, count-1
			}
		}
		return max(size, 0), count
	}
	for n := range sc.names {
		if b, ok := columnSize(st, n); ok {
			size, count = size+b, count+1
		}
	}
	return min(size, *st.Bytes), count
}

// add joins reads of the same table, so each table is listed once.
func (e *Estimate) add(r TableRead) {
	for i := range e.Reads {
		if o := &e.Reads[i]; o.Table == r.Table {
			o.Bytes += r.Bytes
			o.Times++
			o.Sure = o.Sure && r.Sure
			o.AllColumns = o.AllColumns || r.AllColumns
			o.Columns, o.ColumnBytes = max(o.Columns, r.Columns), max(o.ColumnBytes, r.ColumnBytes)
			// One unfiltered read is enough to call the table unfiltered.
			o.Filtered, o.PartitionFilter = o.Filtered && r.Filtered, o.PartitionFilter && r.PartitionFilter
			return
		}
	}
	e.Reads = append(e.Reads, r)
	e.Tables = append(e.Tables, r.Table)
}
