package scan

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/apache/iceberg-go/catalog"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/upkeep"
)

// Iceberg says which catalog to look at. Secrets come from the environment.
type Iceberg struct {
	Type, URI, Warehouse, Region, S3Endpoint string
	Name                                     string // of an SQL catalog
	Credential, Token, Scope, AuthURI        string
	Tables                                   string // pattern like sales.*; empty: all
	Most                                     int
}

func (o Iceberg) open(ctx context.Context) (catalog.Catalog, lake.Settings, error) {
	props := map[string]string{"init_catalog_tables": "false"} // an SQL catalog would make its tables: a scan only reads
	if o.S3Endpoint != "" {
		props[iceio.S3ForceVirtualAddressing] = "false"
	}
	for k, v := range map[string]string{"credential": o.Credential, "token": o.Token, "scope": o.Scope, "oauth2-server-uri": o.AuthURI,
		iceio.S3Region: o.Region, iceio.S3EndpointURL: o.S3Endpoint} {
		if v != "" {
			props[k] = v
		}
	}
	// The person's own sign-in for the storage, as the tools of AWS, Google and Azure find it.
	s := lake.Settings{Catalog: o.Type, Name: cmp.Or(o.Name, "scan"), URI: o.URI, Warehouse: o.Warehouse, Properties: props, OwnIdentity: true, AWS: lake.AWS{Region: o.Region}}
	allow(o.URI, o.S3Endpoint, o.AuthURI)
	cat, err := lake.OpenCatalog(ctx, s)
	if err != nil {
		return nil, s, fmt.Errorf("the catalog cannot be opened: %w", err)
	}
	return cat, s, nil
}

// allow lets the address check of the lake package pass what the person typed, also on this computer.
func allow(addresses ...string) {
	list := os.Getenv("ALLOWED_INTERNAL_HOSTS")
	for _, a := range addresses {
		if u, err := url.Parse(a); err == nil && u.Host != "" {
			list = strings.Trim(list+","+u.Host, ",")
		}
	}
	_ = os.Setenv("ALLOWED_INTERNAL_HOSTS", list)
}

// each calls f for the tables that match, at most o.Most. It returns how many there are.
func (o Iceberg) each(ctx context.Context, cat catalog.Catalog, f func(name string, id table.Identifier)) (matched int, err error) {
	pattern := cmp.Or(strings.ToLower(o.Tables), "*")
	if _, err := path.Match(pattern, ""); err != nil {
		return 0, errors.New("the pattern for tables is not valid")
	}
	var walk func(parent table.Identifier, depth int) error
	walk = func(parent table.Identifier, depth int) error {
		spaces, err := cat.ListNamespaces(ctx, parent)
		if err != nil {
			return fmt.Errorf("the schemas cannot be listed: %w", err)
		}
		for _, ns := range spaces {
			if len(ns) <= len(parent) {
				continue
			}
			for id, err := range cat.ListTables(ctx, ns) {
				if err != nil {
					return fmt.Errorf("the tables of %s cannot be listed: %w", strings.Join(ns, "."), err)
				}
				name := strings.Join(id, ".")
				if ok, _ := path.Match(pattern, strings.ToLower(name)); !ok {
					continue
				}
				if matched++; matched <= o.Most {
					f(name, id)
				}
			}
			if depth < 4 && o.Type != "glue" && o.Type != "sql" { // these have one level
				if err := walk(ns, depth+1); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	}
	return matched, walk(nil, 0)
}

// matters: less than this costs next to nothing, whatever share of a table it is.
const matters = 1 << 30

type measured struct {
	name string
	*upkeep.Health
}

// Scan looks at the tables of the catalog.
func (o Iceberg) Scan(ctx context.Context, say func(string)) (*Report, error) {
	cat, s, err := o.open(ctx)
	if err != nil {
		return nil, err
	}
	r := &Report{Title: "Health of an Iceberg catalog", Of: o.Type + " catalog " + cmp.Or(host(o.URI), o.Warehouse, o.Region), Taken: time.Now()}
	var all []measured
	var failed [][]string
	matched, err := o.each(ctx, cat, func(name string, id table.Identifier) {
		say(name)
		t, err := cat.LoadTable(ctx, id)
		if err == nil {
			var h *upkeep.Health
			if h, err = upkeep.Look(ctx, lake.NewTable(cat, t, s)); err == nil {
				all = append(all, measured{name, h})
				return
			}
		}
		failed = append(failed, []string{name, err.Error()})
	})
	if err != nil {
		return nil, err
	}
	o.judge(r, all, matched, failed)
	return r, nil
}

func host(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return u.Host // without a login
}

func (o Iceberg) judge(r *Report, all []measured, matched int, failed [][]string) {
	var bytes, small, old, unused int64
	var files, smallFiles, oldFiles, unusedFiles, uncounted int
	var many, deletes []string
	for _, m := range all {
		bytes, small, old, unused = bytes+m.Bytes, small+m.SmallBytes, old+m.OldBytes, unused+m.UnusedBytes
		files, smallFiles, oldFiles, unusedFiles = files+m.DataFiles, smallFiles+m.SmallFiles, oldFiles+m.OldFiles, unusedFiles+m.UnusedFiles
		if m.NoFiles != "" {
			uncounted++
		}
		if m.Versions > 500 {
			many = append(many, m.name)
		}
		if m.DeleteFiles > 100 && m.DeleteFiles > m.DataFiles/4 {
			deletes = append(deletes, m.name)
		}
	}
	r.fact("Tables", "%d", len(all))
	r.fact("Data in use", "%s", size(bytes))
	r.fact("Files", "%d", files)
	r.fact("Only for old versions", "%s", size(old))
	r.fact("Used by nothing", "%s", size(unused))

	if smallFiles > 0 {
		level := Look
		if smallFiles*2 > files && smallFiles >= 100 {
			level = Problem
		}
		r.find(level, fmt.Sprintf("%s of %d files are small, together %s.", fmt.Sprint(smallFiles), files, size(small)),
			"A query opens every file. Many small ones make it slow, and each request to the storage costs money.", "Merge them to files of about 256 MB (compaction).")
	}
	if unused > 0 {
		level := Look
		if unused > matters {
			level = Problem
		}
		r.find(level, fmt.Sprintf("%s in %s are used by no version of any table.", size(unused), some(unusedFiles, "file", "files")),
			"They are left over from writers that stopped before they were done. Nobody can read them, and they are paid for every month.",
			"Remove unused files that are older than three days. Younger ones were not counted, they may belong to a write that is still running.")
	}
	if old > 0 {
		level := Look
		if old > bytes && old > matters {
			level = Problem
		}
		r.find(level, fmt.Sprintf("%s in %s are only there for old versions.", size(old), some(oldFiles, "file", "files")),
			"Old versions let people look back. Beyond the days that somebody needs, they only cost.", "Expire old versions, for example all but the last 5 days.")
	}
	if len(many) > 0 {
		r.find(Look, fmt.Sprintf("%s with more than 500 versions: %s.", some(len(many), "table", "tables"), first(many)),
			"The list of versions is read with every query and written with every commit.", "Expire old versions regularly.")
	}
	if len(deletes) > 0 {
		r.find(Look, fmt.Sprintf("%s with many files of deletes: %s.", some(len(deletes), "table", "tables"), first(deletes)),
			"Every query has to apply them to the rows it reads.", "Merge the files, which also applies the deletes.")
	}
	if uncounted > 0 {
		r.find(Unknown, fmt.Sprintf("Old and unused files of %s could not be counted.", some(uncounted, "table", "tables")), "The list below says why.", "")
	}
	if len(failed) > 0 {
		r.find(Unknown, fmt.Sprintf("%s could not be read.", some(len(failed), "table", "tables")), "The list below says why.", "")
	}
	if matched > len(all)+len(failed) {
		r.find(Unknown, fmt.Sprintf("Only %d of %d tables were looked at.", len(all)+len(failed), matched), "", "Use --most to look at more.")
	}
	if len(r.Findings) == 0 && len(all) > 0 {
		r.find(Fine, "No small, old or unused files that matter.", "", "")
	}
	slices.SortStableFunc(all, func(a, b measured) int {
		return cmp.Compare(b.OldBytes+b.UnusedBytes+b.SmallBytes, a.OldBytes+a.UnusedBytes+a.SmallBytes)
	})
	list := Table{Title: "Tables, the ones with most to gain first", Head: []string{"Table", "Rows", "In use", "Files", "Small", "With deletes", "Versions", "Oldest", "Old", "Unused"}}
	why := Table{Title: "Not counted", Head: []string{"Table", "Why"}, Rows: failed}
	for _, m := range all {
		oldest, oldSize, unusedSize := "none", size(m.OldBytes), size(m.UnusedBytes)
		if !m.Oldest.IsZero() {
			oldest = m.Oldest.UTC().Format(time.DateOnly)
		}
		if m.NoFiles != "" {
			oldSize, unusedSize = Unknown, Unknown
			why.Rows = append(why.Rows, []string{m.name, m.NoFiles})
		}
		list.Rows = append(list.Rows, []string{m.name, fmt.Sprint(m.Rows), size(m.Bytes), fmt.Sprint(m.DataFiles), fmt.Sprint(m.SmallFiles), fmt.Sprint(m.DeleteFiles),
			fmt.Sprint(m.Versions), oldest, oldSize, unusedSize})
	}
	r.Tables = append(r.Tables, list, why)
	r.Limits = append(r.Limits, "Files count as small only where a partition has enough of them to merge. Rows are counted from the metadata: deletes by value that were not applied yet are not taken off.")
	if o.Type == "nessie" {
		r.Limits = append(r.Limits, "Nessie keeps versions with branches, tags and commits. What one of the last 5 days used counts as an old version, not as unused.")
	}
}

func first(names []string) string {
	if len(names) > 5 {
		return strings.Join(names[:5], ", ") + fmt.Sprintf(" and %d more", len(names)-5)
	}
	return strings.Join(names, ", ")
}
