package upkeep

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
)

// proposeAfter are the ages, in days, for which waste counts what could move to a cheaper class.
var proposeAfter = []int{30, 90, 180, 365}

type amount struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

func (a *amount) add(size int64) { a.Files, a.Bytes = a.Files+1, a.Bytes+size }

// classUse says in which storage classes the files of a table are.
type classUse struct {
	Provider string             `json:"provider"`
	Current  map[string]*amount `json:"current"` // by class: files of the table as it is now
	Rest     map[string]*amount `json:"rest"`    // and all others in its folder
	Offline  int                `json:"offline_files"`
	ByColumn string             `json:"by_column,omitempty"`
	Old      map[int]*amount    `json:"old"` // by age in days: data files that are not in a cheap class yet
}

// classesOf returns nil when the storage has no classes.
func classesOf(t *lake.Table, in *folder, s *lake.Files) *classUse {
	ages := newAges(t, s)
	out := &classUse{Current: map[string]*amount{}, Rest: map[string]*amount{}, Old: map[int]*amount{}, ByColumn: ages.column}
	for _, d := range proposeAfter {
		out.Old[d] = &amount{}
	}
	for _, f := range in.files {
		if f.provider == "" {
			return nil
		}
		out.Provider = f.provider
		class, use := lake.Classes[f.provider][f.class], out.Rest
		if in.current.has(f.path) {
			use = out.Current
			if class.Offline {
				out.Offline++
			}
		}
		if use[f.class] == nil {
			use[f.class] = &amount{}
		}
		use[f.class].add(f.size)
		age, isData := ages.of(f)
		if !isData || class.Cold || f.size < 128<<10 || time.Since(f.at) < quietBefore {
			continue
		}
		for _, d := range proposeAfter {
			if time.Since(age) >= time.Duration(d)*24*time.Hour {
				out.Old[d].add(f.size)
			}
		}
	}
	if out.Provider == "" {
		return nil
	}
	return out
}

// ages tells how old the rows of a data file are: from its partition where the table is divided by time,
// else from the day the file was written.
type ages struct {
	column string
	until  map[string]time.Time // by file: the end of its partition; zero where the partition does not say
}

func newAges(t *lake.Table, s *lake.Files) *ages {
	a := &ages{until: make(map[string]time.Time, len(s.Data))}
	sizes, byPartition, columns := newPartitionSizes(t, topColumns(t.Schema()), nil), map[string]time.Time{}, map[string]bool{}
	for path, e := range s.Data {
		df := e.DataFile()
		key := lake.PartitionKey(df)
		end, seen := byPartition[key]
		if !seen {
			end = endOf(sizes, df, columns)
			byPartition[key] = end
		}
		a.until[lake.Place(path)] = end
	}
	a.column = strings.Join(slices.Sorted(maps.Keys(columns)), ", ")
	return a
}

func endOf(sizes *partitionSizes, df iceberg.DataFile, columns map[string]bool) (end time.Time) {
	for column, value := range sizes.valuesOf(df) { // without plain columns these are dates and times only
		if at := periodEnd(value); at.After(end) {
			end = at
			columns[column] = true
		}
	}
	return end
}

// periodEnd of 2026, 2026-12, 2026-12-01 or 2026-12-01-05.
func periodEnd(text string) time.Time {
	for _, p := range []struct {
		layout              string
		years, months, days int
		rest                time.Duration
	}{{"2006", 1, 0, 0, 0}, {"2006-01", 0, 1, 0, 0}, {"2006-01-02", 0, 0, 1, 0}, {"2006-01-02-15", 0, 0, 0, time.Hour}} {
		if at, err := time.Parse(p.layout, text); err == nil {
			return at.AddDate(p.years, p.months, p.days).Add(p.rest)
		}
	}
	return time.Time{}
}

// of returns since when a file's rows are old, and false for a file that is not a data file of the present table.
func (a *ages) of(f stored) (time.Time, bool) {
	end, ok := a.until[lake.Place(f.path)]
	if ok && end.IsZero() {
		return f.at, true
	}
	return end, ok
}

// frozenFiles are data files in a cheap class. Merging them would cost for reading and for leaving the class early,
// so they stay as they are.
func frozenFiles(ctx context.Context, t *lake.Table) (map[string]bool, error) {
	store, err := t.Table.FS(ctx)
	if err != nil {
		return nil, err
	}
	files, err := filesOf(ctx, store, t.Metadata().Location())
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, f := range files {
		if lake.Classes[f.provider][f.class].Cold {
			out[lake.Place(f.path)] = true
		}
	}
	return out, nil
}

// countFrozen says how much merging leaves alone.
func countFrozen(ctx context.Context, t *lake.Table, cfg settings, res *compactResult) error {
	if len(cfg.frozen) == 0 {
		return nil
	}
	files, _, err := t.Files(ctx)
	if err != nil {
		return err
	}
	smallest := cfg.compaction().MinFileSizeBytes
	for _, task := range files.Tasks() {
		if cfg.frozen[lake.Place(task.File.FilePath())] && (task.File.FileSizeBytes() < smallest || mostlyDeleted(task)) {
			res.FrozenFiles++
			res.FrozenBytes += task.File.FileSizeBytes()
		}
	}
	return nil
}
