package cost

import (
	"regexp"
	"strconv"
	"strings"

	"dcraft/platform/internal/contract"
)

// partitionColumns gives the source column of each partition field: day(created_at) is
// created_at, bucket(16, id) is id.
func partitionColumns(st *contract.TableStats) map[string]bool {
	out := map[string]bool{}
	for _, f := range st.PartitionColumns {
		f = strings.ToLower(strings.TrimSpace(f))
		if open := strings.IndexByte(f, '('); open >= 0 {
			f = strings.TrimSuffix(f[open+1:], ")")
			f = strings.TrimSpace(f[strings.LastIndexByte(f, ',')+1:])
		}
		out[strings.Trim(f, `"`+"`")] = true
	}
	return out
}

type pruned struct {
	share     float64 // part of the table's bytes that is read
	read, all int
	sure      bool
	why       string
}

// prune works out which partitions the filters leave. A partition we cannot judge counts as read.
func prune(st *contract.TableStats, sizes *tablePartitions, filters []filter) pruned {
	columns := partitionColumns(st)
	var use []filter
	unclear := false
	for _, f := range filters {
		if columns[f.column] {
			if f.op == "" {
				unclear = true
			} else {
				use = append(use, f)
			}
		}
	}
	switch {
	case len(use) == 0 && !unclear:
		return pruned{share: 1, sure: true}
	case len(use) == 0:
		return pruned{share: 1, why: "the effect of the partition filter could not be worked out; this is the most it can read"}
	case sizes == nil || len(sizes.list) == 0 || st.Bytes == nil || *st.Bytes <= 0:
		return pruned{share: 1, why: "partition sizes are not known; this is the most it can read"}
	}
	p := pruned{all: len(sizes.list), sure: !unclear}
	var listed, read int64
	for _, part := range sizes.list {
		listed += part.bytes
		keep := true
		for _, f := range use {
			v, known := sizes.value(part, f.column)
			if !known {
				p.sure = false
				p.why = "some partition values are not known"
				continue
			}
			keep = keep && f.matches(v)
		}
		if keep {
			read += part.bytes
			p.read++
		}
	}
	if rest := *st.Bytes - listed; rest > 0 {
		read += rest // with a complete list, these are deletes for the whole table: always read
		if !sizes.complete {
			p.sure = false
			p.why = "only the largest partitions were measured"
		}
	}
	if whole := max(listed, *st.Bytes); whole > 0 {
		p.share = float64(read) / float64(whole)
	}
	if !sizes.measuredAt.Equal(st.MeasuredAt) {
		p.sure = false
		p.why = "the partitions and the table were measured at different times"
	}
	if unclear {
		p.why = "part of the partition filter could not be worked out; this is the most it can read"
	}
	return p
}

func (f filter) matches(partition string) bool {
	switch f.op {
	case "between":
		return compare(partition, f.values[0], ">=") && compare(partition, f.values[1], "<=")
	case "in":
		for _, v := range f.values {
			if compare(partition, v, "=") {
				return true
			}
		}
		return false
	}
	return compare(partition, f.values[0], f.op)
}

var dateLike = regexp.MustCompile(`^\d{4}(-\d{2}(-\d{2}([T -]\d{2}.*)?)?)?$`)

// compare says whether a partition can hold rows for "column op value". A partition named
// 2026-12 holds the whole month, so dates are compared up to the shorter of the two.
func compare(partition, value, op string) bool {
	if dateLike.MatchString(partition) && dateLike.MatchString(value) {
		partition, value = evenDate(partition), evenDate(value)
		n := min(len(partition), len(value))
		p, v := partition[:n], value[:n]
		switch op {
		case "=":
			return p == v
		case "<":
			midnight := strings.Trim(value[n:], "T-:.0 ") == ""
			return p < v || (p == v && (!midnight || len(partition) < 10))
		case "<=":
			return p <= v
		}
		return p >= v
	}
	a, err1 := strconv.ParseFloat(partition, 64)
	b, err2 := strconv.ParseFloat(value, 64)
	order := strings.Compare(partition, value)
	if err1 == nil && err2 == nil {
		order = 0
		if a < b {
			order = -1
		} else if a > b {
			order = 1
		}
	}
	switch op {
	case "=":
		return order == 0
	case "<":
		return order < 0
	case "<=":
		return order <= 0
	case ">":
		return order > 0
	}
	return order >= 0
}

// evenDate writes the hour the same way in 2026-12-01-05, 2026-12-01T05 and 2026-12-01 05.
func evenDate(s string) string {
	if len(s) > 10 {
		return s[:10] + " " + s[11:]
	}
	return s
}
