package upkeep

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
)

const maxPartitions = 2000

// partitionSize is the size of the files that share these values. Values maps the source column to
// text: 2026, 2026-12, 2026-12-01 or 2026-12-01-05.
type partitionSize struct {
	Values map[string]string `json:"values"`
	Bytes  int64             `json:"bytes"`
	Rows   int64             `json:"rows"`
}

// partitionSizes adds up files per partition. A partition value can be personal, so a value leaves
// this job only when it is a date or a time, or when a person tagged its column "none".
// Partitions that differ only in values we leave out are counted as one.
type partitionSizes struct {
	table    *lake.Table
	names    map[int]string // source column by field id
	plain    map[string]bool
	byFile   map[string]*partitionSize // by partitionKey
	byValues map[string]*partitionSize
}

func newPartitionSizes(t *lake.Table, names map[int]string, plainColumns []string) *partitionSizes {
	p := &partitionSizes{table: t, names: names, plain: map[string]bool{},
		byFile: map[string]*partitionSize{}, byValues: map[string]*partitionSize{}}
	for _, c := range plainColumns {
		p.plain[strings.ToLower(c)] = true
	}
	return p
}

func (p *partitionSizes) add(df iceberg.DataFile, size, rows int64) {
	key := lake.PartitionKey(df)
	part := p.byFile[key]
	if part == nil {
		values := p.valuesOf(df)
		text, _ := json.Marshal(values) // a map of strings always encodes, with its keys in order
		if part = p.byValues[string(text)]; part == nil {
			part = &partitionSize{Values: values}
			p.byValues[string(text)] = part
		}
		p.byFile[key] = part
	}
	part.Bytes += size
	part.Rows += rows
}

func (p *partitionSizes) valuesOf(df iceberg.DataFile) map[string]string {
	out := map[string]string{}
	spec := p.table.Metadata().PartitionSpecByID(int(df.SpecID()))
	if spec == nil {
		return out
	}
	values := df.Partition()
	for _, f := range spec.Fields() {
		if len(f.SourceIDs) != 1 {
			continue
		}
		name := p.names[f.SourceIDs[0]]
		if name == "" {
			continue
		}
		// Of day(at) and hour(at), the longer text says more.
		if text := p.text(f.Transform, values[f.FieldID], name); len(text) > len(out[name]) {
			out[name] = text
		}
	}
	return out
}

// text is "" for a value that must not leave the job, or that says nothing about the column.
func (p *partitionSizes) text(transform iceberg.Transform, value any, column string) string {
	if value == nil || transform == nil {
		return ""
	}
	switch transform.String() {
	case "year", "month", "day", "hour":
		if text := transform.ToHumanString(nil, value); text != "null" {
			return text
		}
	case "identity":
		switch v := value.(type) {
		case iceberg.Date:
			return v.ToTime().Format("2006-01-02")
		case iceberg.Timestamp: // to the hour: readers take a shorter time as a range
			return v.ToTime().UTC().Format("2006-01-02-15")
		case iceberg.TimestampNano:
			return v.ToTime().UTC().Format("2006-01-02-15")
		}
		if p.plain[column] {
			return transform.ToHumanString(nil, value)
		}
	}
	return "" // buckets, and shortened values, which would not equal the value a query asks for
}

// largest returns the biggest partitions, and whether that is all of them. It returns none when no
// value may be told, because a list without values helps nobody.
func (p *partitionSizes) largest() (list []partitionSize, complete bool) {
	list = []partitionSize{}
	useful := false
	for _, part := range p.byValues {
		part.Rows = max(part.Rows, 0)
		useful = useful || len(part.Values) > 0
	}
	if !useful {
		return list, false
	}
	keys := make([]string, 0, len(p.byValues))
	for k := range p.byValues {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(p.byValues[b].Bytes, p.byValues[a].Bytes), strings.Compare(a, b))
	})
	complete = len(keys) <= maxPartitions
	for _, k := range keys[:min(len(keys), maxPartitions)] {
		list = append(list, *p.byValues[k])
	}
	return list, complete
}
