package doctext

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/requests"
)

// tableTime is the most that the search for tables may take in one file. The pages after it keep
// their words, only not in rows.
const tableTime = 10 * time.Second

// glyph is one character of a page and where it stands. Points, from the bottom left.
type glyph struct {
	text                     string
	left, right, bottom, top float64
}

func (g glyph) blank() bool     { return strings.TrimSpace(g.text) == "" }
func (g glyph) middle() float64 { return (g.top + g.bottom) / 2 }

// rowsOf returns the text of a page with its tables written row by row, such as "| a | b |".
// Everything outside of tables stays as it was, and so does the page when anything is unclear.
func rowsOf(inst pdfium.Pdfium, at requests.Page, text string) string {
	if strings.Count(text, "\n") < 2 {
		return text
	}
	page, err := inst.GetPageTextStructured(&requests.GetPageTextStructured{Page: at, Mode: requests.GetPageTextStructuredModeChars})
	if err != nil {
		return text
	}
	all := make([]glyph, len(page.Chars))
	for i, c := range page.Chars {
		p := c.PointPosition
		all[i] = glyph{c.Text, p.Left, p.Right, p.Bottom, p.Top}
		if turned := math.Mod(float64(c.Angle), 2*math.Pi); turned > 0.02 && turned < 2*math.Pi-0.02 && !all[i].blank() {
			return text
		}
	}
	return tablesIn(all, text)
}

func tablesIn(all []glyph, text string) string {
	var b strings.Builder
	for _, g := range all {
		b.WriteString(g.text)
	}
	if squeeze(b.String()) != squeeze(text) {
		return text // the two ways to read the page differ, so nothing is moved
	}
	found := find(all)
	if len(found) == 0 {
		return text
	}
	b.Reset()
	owner := make([]int, len(all)) // 0 is no table
	for n, t := range found {
		for _, i := range t.chars {
			owner[i] = n + 1
		}
	}
	written, last := map[int]bool{}, 0
	for i, g := range all {
		if g.blank() {
			if next := following(all, owner, i); last == 0 || next != last {
				b.WriteString(g.text)
			}
			continue
		}
		if last = owner[i]; last == 0 {
			b.WriteString(g.text)
		} else if !written[last] {
			written[last] = true
			if s := b.String(); s != "" && !strings.HasSuffix(s, "\n") {
				b.WriteByte('\n')
			}
			b.WriteString(found[last-1].text)
		}
	}
	return b.String()
}

func following(all []glyph, owner []int, i int) int {
	for ; i < len(all); i++ {
		if !all[i].blank() {
			return owner[i]
		}
	}
	return 0
}

func squeeze(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\x00", "")), "")
}

type span struct{ from, to float64 }

type textLine struct {
	chars       []int // from left to right
	top, bottom float64
	free        []span // where nothing stands
}

func (l textLine) height() float64 { return l.top - l.bottom }

type table struct {
	chars []int
	text  string
}

const (
	cellGap   = 0.9 // times the height of the line: space that starts a new cell
	columnGap = 0.5 // times the height: space that all rows of a table leave between two columns
)

// find looks for lines below each other that leave the same places free.
func find(all []glyph) (out []table) {
	lines := linesOf(all)
	for i := 0; i < len(lines); {
		if !lines[i].cells() {
			i++
			continue
		}
		free, end, tall, wide := lines[i].free, i+1, lines[i].height(), 0.0
		for next := i + 1; next < len(lines) && next-end < 3; next++ {
			l := lines[next]
			down := lines[next-1].bottom - l.top
			if down > max(3*l.height(), 3*lines[next-1].height(), 1.3*wide) {
				break
			}
			wide = max(wide, down)
			tall = max(tall, l.height())
			both := overlap(free, l.free)
			now, before := gaps(both, tall), gaps(free, tall)
			if len(now) == 0 || end-i >= 3 && len(now) < len(before) || !l.fits(now) {
				break
			}
			if free = both; l.cells() {
				end = next + 1
			}
		}
		free = lines[i].free
		for _, l := range lines[i+1 : end] {
			free = overlap(free, l.free)
		}
		if t, ok := write(all, lines[i:end], free); ok {
			out = append(out, t)
			i = end
		} else {
			i++
		}
	}
	return out
}

// linesOf sorts the characters into lines, from top to bottom. The tall ones make the lines, and
// points and commas join the nearest.
func linesOf(all []glyph) (lines []textLine) {
	var tall, small []int
	var heights []float64
	for _, g := range all {
		if !g.blank() {
			heights = append(heights, g.top-g.bottom)
		}
	}
	if len(heights) == 0 {
		return nil
	}
	slices.Sort(heights)
	least := 0.65 * heights[len(heights)/2]
	for i, g := range all {
		if g.blank() {
			continue
		}
		if g.top-g.bottom >= least {
			tall = append(tall, i)
		} else {
			small = append(small, i)
		}
	}
	slices.SortStableFunc(tall, func(a, b int) int { return compare(all[b].middle(), all[a].middle()) })
	for _, i := range tall {
		g := all[i]
		if n := len(lines); n > 0 && g.middle() > lines[n-1].bottom+0.15*lines[n-1].height() {
			l := &lines[n-1]
			l.chars, l.top, l.bottom = append(l.chars, i), max(l.top, g.top), min(l.bottom, max(g.bottom, l.bottom-0.4*l.height()))
			continue
		}
		lines = append(lines, textLine{chars: []int{i}, top: g.top, bottom: g.bottom})
	}
	for _, i := range small {
		at, _ := slices.BinarySearchFunc(lines, all[i].middle(), func(l textLine, y float64) int { return compare(y, (l.top+l.bottom)/2) })
		best, far := 0, math.Inf(1)
		for n := max(at-1, 0); n <= min(at, len(lines)-1); n++ {
			if d := max(lines[n].bottom-all[i].middle(), all[i].middle()-lines[n].top, 0); d < far {
				best, far = n, d
			}
		}
		lines[best].chars = append(lines[best].chars, i)
	}
	for n := range lines {
		l := &lines[n]
		slices.SortStableFunc(l.chars, func(a, b int) int { return compare(all[a].left, all[b].left) })
		end := math.Inf(-1)
		for _, i := range l.chars {
			if g := all[i]; g.left > end {
				l.free = append(l.free, span{end, g.left})
			}
			end = max(end, all[i].right)
		}
		l.free = append(l.free, span{end, math.Inf(1)})
	}
	return lines
}

func compare(a, b float64) int {
	if a < b {
		return -1
	} else if a > b {
		return 1
	}
	return 0
}

// cells says whether a line has a wide space inside.
func (l textLine) cells() bool { return len(gaps(l.free, l.height()*cellGap/columnGap)) > 0 }

// fits says whether every wide space of a line lies between two columns.
func (l textLine) fits(between []span) bool {
	for _, own := range gaps(l.free, l.height()*cellGap/columnGap) {
		if len(overlap([]span{own}, between)) == 0 {
			return false
		}
	}
	return true
}

// gaps are the free places that can divide columns. The two margins do not.
func gaps(free []span, height float64) (out []span) {
	for _, s := range free {
		if !math.IsInf(s.from, 0) && !math.IsInf(s.to, 0) && s.to-s.from >= columnGap*height {
			out = append(out, s)
		}
	}
	return out
}

func overlap(a, b []span) (out []span) {
	for i, j := 0, 0; i < len(a) && j < len(b); {
		if s := (span{max(a[i].from, b[j].from), min(a[i].to, b[j].to)}); s.from < s.to {
			out = append(out, s)
		}
		if a[i].to < b[j].to {
			i++
		} else {
			j++
		}
	}
	return out
}

const (
	proseCell  = 20 // letters: a column of longer lines may be prose
	mostCell   = 80
	markerCell = 3 // a first column of "1." or a dot is a list
)

// write turns lines into the rows of a table, unless they are something else, such as the two
// columns of a newspaper.
func write(all []glyph, lines []textLine, free []span) (t table, ok bool) {
	tall := 0.0
	for _, l := range lines {
		tall = max(tall, l.height())
	}
	between := columnsOf(lines, gaps(free, tall), tall)
	columns := len(between) + 1
	if columns < 2 || len(lines) < 2 || columns == 2 && len(lines) < 3 {
		return t, false
	}
	cells, parts := make([][]string, len(lines)), make([][][]int, len(lines))
	for n, l := range lines { // every character belongs to the column it begins in
		parts[n] = make([][]int, columns)
		for _, i := range l.chars {
			c := 0
			for c < len(between) && all[i].left >= between[c].to-0.01 {
				c++
			}
			parts[n][c] = append(parts[n][c], i)
			t.chars = append(t.chars, i)
		}
		for _, p := range parts[n] {
			cells[n] = append(cells[n], cell(all, p))
		}
	}
	for c := range columns {
		letters, used := 0, 0
		for n := range lines {
			if len(parts[n][c]) > 0 {
				used++
				letters += len(parts[n][c])
			}
		}
		if used == 0 {
			continue
		}
		mean := float64(letters) / float64(used)
		if mean > mostCell || mean > proseCell && alone(all, parts, c) || columns == 2 && c == 0 && mean <= markerCell {
			return t, false
		}
	}
	rows, filled := joined(lines, cells), 0
	for _, row := range rows {
		for _, text := range row {
			if text != "" {
				filled++
			}
		}
	}
	if len(rows) < 2 || 2*filled < columns*len(rows) {
		return t, false
	}
	var b strings.Builder
	for _, row := range rows {
		b.WriteString("| " + strings.Join(row, " | ") + " |\n")
	}
	t.text = b.String()
	return t, true
}

// columnsOf leaves out the places that only look like the space between two columns: the space
// between two words of one long line, where the other lines have nothing.
func columnsOf(lines []textLine, between []span, tall float64) (out []span) {
	for k, g := range between {
		left, right := math.Inf(-1), math.Inf(1)
		if k > 0 {
			left = between[k-1].from
		}
		if k+1 < len(between) {
			right = between[k+1].to
		}
		both, widest := 0, 0.0
		for _, l := range lines {
			for _, s := range l.free {
				if s.from <= g.from && s.to >= g.to && s.from > left && s.to < right {
					both, widest = both+1, max(widest, s.to-s.from)
				}
			}
		}
		if widest >= 1.1*tall || 2*both >= len(lines) {
			out = append(out, g)
		}
	}
	return out
}

// alone says whether the lines of a column follow each other in the file with nothing of the other
// columns between them. That is how prose is stored.
func alone(all []glyph, parts [][][]int, c int) bool {
	follow, pairs := 0, 0
	for n := 1; n < len(parts); n++ {
		a, b := parts[n-1][c], parts[n][c]
		if len(a) == 0 || len(b) == 0 {
			continue
		}
		pairs++
		from, to := slices.Max(a)+1, slices.Min(b)
		for from < to && all[from].blank() {
			from++
		}
		if from == to {
			follow++
		}
	}
	return pairs > 0 && 2*follow > pairs
}

// cell puts characters together. A space is where the file has one, or where there is room for one.
func cell(all []glyph, chars []int) string {
	var b strings.Builder
	for n, i := range chars {
		if n > 0 {
			before := all[chars[n-1]]
			apart := i > 0 && all[i-1].blank()
			if h := max(before.top-before.bottom, all[i].top-all[i].bottom); chars[n-1] >= i || !apart && chars[n-1] != i-1 {
				apart = all[i].left-before.right > 0.28*h // they are not neighbours in the file
			}
			if apart {
				b.WriteByte(' ')
			}
		}
		if all[i].text == "|" {
			b.WriteByte('\\')
		}
		b.WriteString(all[i].text)
	}
	return b.String()
}

// joined puts the lines of a longer cell into one row. Such lines have nothing in the first column
// and stand closer to each other than the rows do.
func joined(lines []textLine, cells [][]string) (rows [][]string) {
	middle := func(n int) float64 { return (lines[n].top + lines[n].bottom) / 2 }
	var firsts []int
	near := math.Inf(1)
	for n := range lines {
		if cells[n][0] != "" {
			if len(firsts) > 0 {
				near = min(near, middle(firsts[len(firsts)-1])-middle(n))
			}
			firsts = append(firsts, n)
		}
	}
	if math.IsInf(near, 1) {
		return cells
	}
	near *= 0.85
	for from := 0; from < len(lines); {
		to := from + 1 // the lines that stand close together
		for to < len(lines) && middle(to-1)-middle(to) < near {
			to++
		}
		var own []int
		for n := from; n < to; n++ {
			if cells[n][0] != "" {
				own = append(own, n)
			}
		}
		base := len(rows)
		for range max(len(own), 1) {
			rows = append(rows, make([]string, len(cells[0])))
		}
		for n := from; n < to; n++ {
			at := 0
			for k, m := range own {
				if cells[from][0] != "" && m <= n || cells[from][0] == "" && math.Abs(middle(m)-middle(n)) < math.Abs(middle(own[at])-middle(n)) {
					at = k
				}
			}
			for c, text := range cells[n] {
				rows[base+at][c] = strings.TrimSpace(rows[base+at][c] + " " + text)
			}
		}
		from = to
	}
	return rows
}
