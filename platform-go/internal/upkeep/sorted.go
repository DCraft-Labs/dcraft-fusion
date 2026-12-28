package upkeep

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"

	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// Sorting files by the columns that queries filter on lets engines skip files and parts of files.
//
// Rows that are not sorted yet are sorted in memory, so only sortBytes of files at a time. Files that are
// sorted are merged as streams. A partition is therefore put in order in up to three passes: files that
// are too large for memory are cut, all files are sorted, and the sorted files are merged into files of the
// full size whose ranges do not overlap. That is done once a partition is cold: while rows arrive, every
// pass would be undone by the next ones.
//
// A z-order is not offered: iceberg-go has none, and sorting by a computed value would need our own writer.
const (
	mergeWidth = 16       // sorted files read side by side
	coldBytes  = 20 << 30 // rewritten per job, so that one table does not keep the others waiting
	coldPasses = 3
)

// Decoded, and twice as is, this can reach about 1 GB. It is a variable only for tests.
var sortBytes int64 = 64 << 20

// sortOrder makes the table know the order, and returns it with the id that sorted files carry. It does not become
// the table's default: writers sort every batch when there is one, which would slow the sink down for nothing.
func sortOrder(ctx context.Context, t *lake.Table, columns []string) (*lake.Table, *table.SortOrder, error) {
	fields := make([]table.SortField, 0, len(columns))
	for _, name := range columns {
		f, ok := t.Schema().FindFieldByNameCaseInsensitive(name)
		if !ok {
			return t, nil, fmt.Errorf("column %s is not in the table", name)
		}
		if comparerOf(f.Type) == nil {
			return t, nil, fmt.Errorf("files cannot be sorted by column %s, because it is of type %s", name, f.Type)
		}
		fields = append(fields, table.SortField{SourceIDs: []int{f.ID}, Transform: iceberg.IdentityTransform{}, Direction: table.SortASC, NullOrder: table.NullsLast})
	}
	want, err := table.NewSortOrder(1, fields)
	if err != nil {
		return t, nil, err
	}
	if have := knownOrder(t, want); have != nil {
		return t, have, nil
	}
	done, err := t.Commit(ctx, func(_ context.Context, now *lake.Table, tx *table.Transaction) error {
		if knownOrder(now, want) != nil {
			return lake.ErrNothingToCommit
		}
		if err := tx.ReplaceSortOrder(want); err != nil {
			return err
		}
		return tx.ReplaceSortOrder(now.SortOrder())
	})
	if err != nil {
		return t, nil, err
	}
	have := knownOrder(done, want)
	if have == nil {
		return done, nil, fmt.Errorf("the catalog did not keep the sort order")
	}
	return done, have, nil
}

func knownOrder(t *lake.Table, want table.SortOrder) *table.SortOrder {
	for _, o := range t.Metadata().SortOrders() {
		if o.Len() != want.Len() {
			continue
		}
		same := true
		for i := range o.Len() {
			same = same && o.Field(i).Equals(want.Field(i))
		}
		if same {
			return &o
		}
	}
	return nil
}

// coldGroups picks the next rewrites for these partitions. One call plans one pass.
func coldGroups(t *lake.Table, tasks []table.FileScanTask, order table.SortOrder, cold map[string]bool) (out []group) {
	parts := map[string][]table.FileScanTask{}
	for _, task := range tasks {
		key := lake.PartitionKey(task.File)
		parts[key] = append(parts[key], task)
	}
	first, _ := t.Schema().FindFieldByID(order.Field(0).FirstSourceID())
	compare := comparerOf(first.Type)
	for key, files := range parts {
		if !cold[key] {
			continue
		}
		var plain []table.FileScanTask
		large := false
		for _, f := range files {
			switch {
			case sortedBy(t, f.File, order):
			case f.File.FileSizeBytes() > sortBytes*3/2:
				large = true
				out = append(out, group{CompactionTaskGroup: groupOf(key, []table.FileScanTask{f}), cut: true})
			default:
				plain = append(plain, f)
			}
		}
		byLower := func(a, b table.FileScanTask) int {
			return compareBound(compare, a.File.LowerBoundValues()[first.ID], b.File.LowerBoundValues()[first.ID])
		}
		slices.SortStableFunc(plain, byLower)
		for _, g := range pack(plain, sortBytes, math.MaxInt) {
			out = append(out, group{CompactionTaskGroup: groupOf(key, g), order: &order})
		}
		if large || len(plain) > 0 {
			continue // merged when all are sorted
		}
		slices.SortStableFunc(files, byLower)
		for _, g := range pack(files, math.MaxInt64, mergeWidth) {
			if overlap(g, first.ID, compare) > 2 {
				out = append(out, group{CompactionTaskGroup: groupOf(key, g), order: &order})
			}
		}
	}
	slices.SortFunc(out, func(a, b group) int { return cmp.Compare(a.PartitionKey, b.PartitionKey) })
	return out
}

// coldPartitions are those that got no new data file since that sequence number.
func coldPartitions(tasks []table.FileScanTask, before int64) map[string]bool {
	cold := map[string]bool{}
	for _, task := range tasks {
		key := lake.PartitionKey(task.File)
		still, seen := cold[key]
		cold[key] = (still || !seen) && task.DataSequenceNumber != nil && *task.DataSequenceNumber <= before
	}
	return cold
}

// sortedBy reports whether a file can be merged as a stream (presortedPartitions in iceberg-go has the same rule).
func sortedBy(t *lake.Table, f iceberg.DataFile, order table.SortOrder) bool {
	id := f.SortOrderID()
	return id != nil && *id == order.OrderID() && int(f.SpecID()) == t.Metadata().DefaultPartitionSpec()
}

// canSort reports whether the order can be made without holding too much in memory.
func canSort(t *lake.Table, tasks []table.FileScanTask, size int64, order table.SortOrder) bool {
	return size <= sortBytes*3/2 || (len(tasks) <= mergeWidth &&
		!slices.ContainsFunc(tasks, func(f table.FileScanTask) bool { return !sortedBy(t, f.File, order) }))
}

func groupOf(key string, tasks []table.FileScanTask) table.CompactionTaskGroup {
	g := table.CompactionTaskGroup{PartitionKey: key, Tasks: tasks}
	for _, t := range tasks {
		g.TotalSizeBytes += t.File.FileSizeBytes()
	}
	return g
}

// pack cuts a list into runs of at most this many bytes and files.
func pack(tasks []table.FileScanTask, most int64, count int) (out [][]table.FileScanTask) {
	from, size := 0, int64(0)
	for i, t := range tasks {
		if n := t.File.FileSizeBytes(); i > from && (n > most-size || i-from == count) {
			out = append(out, tasks[from:i])
			from, size = i, 0
		}
		size += t.File.FileSizeBytes()
	}
	if from < len(tasks) {
		out = append(out, tasks[from:])
	}
	return out
}

// overlap is the largest number of files that may hold the same value. Neighbours touch even in perfect order,
// because long text bounds are shortened, so up to two is good. Files without bounds hold only empty values.
func overlap(tasks []table.FileScanTask, column int, compare func(a, b []byte) int) int {
	most := 0
	for _, t := range tasks {
		at := t.File.LowerBoundValues()[column]
		if len(at) == 0 {
			continue
		}
		n := 0
		for _, o := range tasks {
			low, high := o.File.LowerBoundValues()[column], o.File.UpperBoundValues()[column]
			// A range that only begins or ends here does not count: many rows may have the same value.
			if len(low) > 0 && len(high) > 0 && compare(low, at) <= 0 && (compare(at, high) < 0 || bytes.Equal(low, high) && bytes.Equal(low, at)) {
				n++
			}
		}
		most = max(most, n)
	}
	return most
}

func compareBound(compare func(a, b []byte) int, a, b []byte) int {
	if len(a) == 0 || len(b) == 0 {
		return cmp.Compare(len(b), len(a)) // without bounds last
	}
	return compare(a, b)
}

// comparerOf compares column bounds, which are stored as Iceberg's single-value bytes. Nil for types that cannot be sorted by.
func comparerOf(t iceberg.Type) func(a, b []byte) int {
	switch t.(type) {
	case iceberg.Int32Type, iceberg.DateType, iceberg.Int64Type, iceberg.TimestampType, iceberg.TimestampTzType, iceberg.TimestampNsType, iceberg.TimestampTzNsType, iceberg.TimeType:
		return func(a, b []byte) int { return cmp.Compare(whole(a), whole(b)) }
	case iceberg.Float32Type, iceberg.Float64Type:
		return func(a, b []byte) int { return cmp.Compare(fraction(a), fraction(b)) }
	case iceberg.StringType, iceberg.UUIDType:
		return bytes.Compare
	case iceberg.DecimalType:
		return compareDecimal
	}
	return nil
}

func whole(b []byte) int64 {
	switch len(b) {
	case 4:
		return int64(int32(binary.LittleEndian.Uint32(b)))
	case 8:
		return int64(binary.LittleEndian.Uint64(b))
	}
	return 0
}

func fraction(b []byte) float64 {
	if len(b) == 4 { // a column that was widened keeps its old bounds
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(b))
}

// compareDecimal compares two's complement numbers with the highest byte first, of any length.
func compareDecimal(a, b []byte) int {
	minus := func(x []byte) bool { return len(x) > 0 && x[0]&0x80 != 0 }
	if minus(a) != minus(b) {
		if minus(a) {
			return -1
		}
		return 1
	}
	fill := byte(0)
	if minus(a) {
		fill = 0xff
	}
	n := max(len(a), len(b))
	wide := func(x []byte) []byte { return append(bytes.Repeat([]byte{fill}, n-len(x)), x...) }
	return bytes.Compare(wide(a), wide(b))
}
