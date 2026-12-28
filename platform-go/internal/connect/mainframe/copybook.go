// Package mainframe reads records that programs on an IBM mainframe wrote: EBCDIC text, zoned and
// packed numbers, binary numbers, in the order that a COBOL copybook describes.
//
// Sizes, signs and places follow IBM's "Enterprise COBOL for z/OS Language Reference" (PICTURE,
// USAGE, SIGN, OCCURS and REDEFINES clauses) and "z/Architecture Principles of Operation" (decimal
// and hexadecimal floating-point formats).
package mainframe

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Limits: a copybook is text that somebody typed.
const (
	mostText     = 1 << 20
	mostItems    = 10_000
	mostRecord   = 1 << 20 // bytes; z/OS allows 32,760 for most kinds of files
	mostElements = 100_000 // values of one record, all tables multiplied out
)

type usage int

const (
	inherit  usage = iota
	display        // characters
	binary         // COMP, COMP-4, COMP-5, BINARY
	packed         // COMP-3, PACKED-DECIMAL
	float32s       // COMP-1
	float64s       // COMP-2
	national       // UTF-16
)

// item is one line of a copybook with what lies below it.
type item struct {
	level     int
	name      string // as in the copybook; empty for FILLER
	column    string // name in the table
	redefines string
	view      *item // the item whose place it takes
	redefined bool  // others take its place
	usage     usage
	pic       *picture
	leading   bool // the sign is before the digits
	separate  bool // the sign has a character of its own
	least     int  // of OCCURS … DEPENDING ON
	most      int  // 0: no OCCURS
	countBy   string
	line      int
	parent    *item
	below     []*item
	signSet   bool
	when      *rule
}

// picture is what a PICTURE clause says.
type picture struct {
	size     int // characters that are stored
	digits   int // digits of the number, for sizes of binary and packed numbers
	scale    int // digits after the point; below 0 for P on the right
	signed   bool
	number   bool // only 9, S, V and P
	national bool
}

var (
	cutLevel  = regexp.MustCompile(`^\d\d?\s`)
	occurs    = regexp.MustCompile(`^\d+$`)
	wordEnd   = regexp.MustCompile(`\.(\s|$)`)
	repeated  = regexp.MustCompile(`^\((\d{1,7})\)`)
	cobolName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
)

// lines takes away sequence numbers, comments and what stands after column 72. Copybooks that do not
// keep to the columns are read as free text.
func lines(text string) []string {
	raw := strings.Split(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\t", "    "), "\n")
	fixed, first, more := true, -1, false
	for i, l := range raw {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if first < 0 {
			if first = i; cutLevel.MatchString(l) {
				continue // forms remove the spaces before a text, so its first line tells nothing
			}
		}
		more = true
		if len(l) < 7 {
			fixed = fixed && strings.Trim(l, " 0123456789") == ""
			continue
		}
		area := l[:6]
		// Sequence numbers are six digits. "    05 A" at the start of a line is not one.
		if strings.TrimSpace(area) != "" && strings.Trim(area, "0123456789") != "" || !strings.ContainsRune(" */-dD$", rune(l[6])) {
			fixed = false
		}
	}
	if fixed = fixed && more; fixed && cutLevel.MatchString(raw[first]) {
		raw[first] = "       " + raw[first]
	}
	out := make([]string, len(raw))
	for i, l := range raw {
		if fixed {
			if len(l) < 7 || strings.ContainsRune("*/$", rune(l[6])) {
				continue
			}
			l = l[7:min(len(l), 72)]
		} else if s := strings.TrimSpace(l); strings.HasPrefix(s, "*") || strings.HasPrefix(s, "/") {
			continue
		}
		if at := strings.Index(l, "*>"); at >= 0 {
			l = l[:at]
		}
		out[i] = l
	}
	return out
}

type statement struct {
	words []string
	line  int
}

// statements splits the text at periods. A period inside a picture such as 9.99 or a text in quotes ends nothing.
func statements(text string) ([]statement, error) {
	var out []statement
	var words []string
	start := 0
	end := func(line int) {
		if len(words) > 0 {
			out = append(out, statement{words, start})
		}
		words = nil
	}
	add := func(w string, line int) {
		if len(words) == 0 {
			start = line
		}
		words = append(words, w)
	}
	for n, l := range lines(text) {
		line := n + 1
		for l = strings.TrimLeft(l, " ,;"); l != ""; l = strings.TrimLeft(l, " ,;") {
			if q := l[0]; q == '\'' || q == '"' {
				close := strings.IndexByte(l[1:], q)
				if close < 0 {
					return nil, fmt.Errorf("line %d: a text in quotation marks does not end", line)
				}
				add(l[:close+2], line)
				l = l[close+2:]
				if strings.HasPrefix(l, ".") {
					end(line)
					l = l[1:]
				}
				continue
			}
			w := l
			if at := strings.IndexByte(l, ' '); at >= 0 {
				w = l[:at]
			}
			l = l[len(w):]
			if at := wordEnd.FindStringIndex(w); at != nil {
				if w = w[:at[0]]; w != "" {
					add(w, line)
				}
				end(line)
				continue
			}
			add(strings.TrimRight(w, ",;"), line)
		}
	}
	if len(words) > 0 {
		return nil, fmt.Errorf("line %d: the description of %s has no period at its end", start, strings.Join(words[:min(2, len(words))], " "))
	}
	return out, nil
}

// parse builds the tree of a copybook. More than one record (level 01) are different views of the same place.
func parse(text string) (*item, error) {
	if len(text) > mostText {
		return nil, errors.New("the copybook is longer than 1 MB")
	}
	list, err := statements(text)
	if err != nil {
		return nil, err
	}
	root := &item{level: 0, usage: display}
	last, count := root, 0
	for _, s := range list {
		it, err := describe(s)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", s.line, err)
		}
		if it == nil {
			continue
		}
		if count++; count > mostItems {
			return nil, fmt.Errorf("the copybook has more than %d fields", mostItems)
		}
		parent := last
		for parent.level >= it.level {
			parent = parent.parent
		}
		if parent.pic != nil {
			return nil, fmt.Errorf("line %d: %s has a picture, so nothing can lie below it", s.line, parent.shown())
		}
		if n := len(parent.below); n > 0 && parent.below[n-1].level != it.level {
			return nil, fmt.Errorf("line %d: the level %02d does not fit the lines above it", s.line, it.level)
		}
		it.parent = parent
		parent.below = append(parent.below, it)
		last = it
	}
	if len(root.below) == 0 {
		return nil, errors.New("the copybook describes no field")
	}
	if err := root.settle(); err != nil {
		return nil, err
	}
	return root, nil
}

func (it *item) elementary() bool { return len(it.below) == 0 }

func describe(s statement) (*item, error) {
	w := s.words
	level, err := strconv.Atoi(w[0])
	switch {
	case err != nil && strings.EqualFold(w[0], "COPY"):
		return nil, errors.New("COPY names another copybook. Put its text here instead")
	case err != nil:
		return nil, fmt.Errorf("a line must begin with a level number, not with %q", clip(w[0]))
	case level == 88, level == 66: // names for values, and other names for fields
		return nil, nil
	case level == 77:
		level = 1
	case level < 1 || level > 49:
		return nil, fmt.Errorf("the level %d does not exist", level)
	}
	it := &item{level: level, line: s.line}
	w = w[1:]
	if len(w) > 0 && !clause(w[0]) {
		if !cobolName.MatchString(w[0]) {
			return nil, fmt.Errorf("%q is not a name", clip(w[0]))
		}
		if !strings.EqualFold(w[0], "FILLER") {
			it.name = strings.ToUpper(w[0])
		}
		w = w[1:]
	}
	return it, it.clauses(w)
}

func clip(s string) string {
	if len(s) > 40 {
		return strings.ToValidUTF8(s[:40], "") + "…"
	}
	return s
}

func clause(w string) bool {
	switch strings.ToUpper(w) {
	case "REDEFINES", "OCCURS", "PIC", "PICTURE", "USAGE", "SIGN", "VALUE", "VALUES", "SYNC", "SYNCHRONIZED", "JUST", "JUSTIFIED", "BLANK", "EXTERNAL", "GLOBAL", "LEADING", "TRAILING":
		return true
	}
	return usages(w) != inherit
}

func usages(w string) usage {
	switch strings.ToUpper(w) {
	case "DISPLAY":
		return display
	case "COMP", "COMPUTATIONAL", "COMP-4", "COMPUTATIONAL-4", "COMP-5", "COMPUTATIONAL-5", "BINARY":
		return binary
	case "COMP-3", "COMPUTATIONAL-3", "PACKED-DECIMAL":
		return packed
	case "COMP-1", "COMPUTATIONAL-1":
		return float32s
	case "COMP-2", "COMPUTATIONAL-2":
		return float64s
	case "NATIONAL":
		return national
	}
	return inherit
}

// words is a list that is read from its start.
type words []string

func (w *words) next() string {
	if len(*w) == 0 {
		return ""
	}
	first := (*w)[0]
	*w = (*w)[1:]
	return first
}

func (w *words) skip(any ...string) bool {
	if len(*w) == 0 {
		return false
	}
	for _, a := range any {
		if strings.EqualFold((*w)[0], a) {
			*w = (*w)[1:]
			return true
		}
	}
	return false
}

func (it *item) clauses(list []string) (err error) {
	w := words(list)
	for len(w) > 0 {
		word := strings.ToUpper(w.next())
		switch word {
		case "REDEFINES":
			if it.redefines = strings.ToUpper(w.next()); it.redefines == "" {
				return errors.New("REDEFINES names no field")
			}
		case "PIC", "PICTURE":
			w.skip("IS")
			if it.pic, err = readPicture(w.next()); err != nil {
				return err
			}
		case "USAGE":
			w.skip("IS")
			if it.usage = usages(w.next()); it.usage == inherit {
				return errors.New("this USAGE cannot be read. DISPLAY, COMP, COMP-1 to COMP-5, BINARY, PACKED-DECIMAL and NATIONAL can")
			}
		case "SIGN", "LEADING", "TRAILING":
			if word == "SIGN" {
				w.skip("IS")
				if word = strings.ToUpper(w.next()); word != "LEADING" && word != "TRAILING" {
					return errors.New("SIGN must be LEADING or TRAILING")
				}
			}
			it.signSet, it.leading, it.separate = true, word == "LEADING", w.skip("SEPARATE")
			w.skip("CHARACTER")
		case "OCCURS":
			if err := it.occurs(&w); err != nil {
				return err
			}
		case "VALUE", "VALUES":
			for w.skip("IS", "ARE", "ALL"); len(w) > 0 && !clause(w[0]); {
				w.next()
			}
		case "JUST", "JUSTIFIED":
			w.skip("RIGHT")
		case "BLANK":
			w.skip("WHEN")
			w.skip("ZERO", "ZEROS", "ZEROES")
		case "EXTERNAL", "GLOBAL":
		case "SYNC", "SYNCHRONIZED":
			return errors.New("SYNCHRONIZED puts unused bytes between fields. Take the word out, and write the unused bytes as FILLER fields")
		default:
			if it.usage = usages(word); it.usage == inherit {
				return fmt.Errorf("the word %q is not understood here", clip(word))
			}
		}
	}
	return nil
}

func (it *item) occurs(w *words) error {
	number := func() (int, error) {
		text := w.next()
		n, err := strconv.Atoi(text)
		if !occurs.MatchString(text) || err != nil || n > mostElements {
			return 0, fmt.Errorf("OCCURS needs a number of at most %d", mostElements)
		}
		return n, nil
	}
	n, err := number()
	if err != nil {
		return err
	}
	it.least, it.most = n, n
	if w.skip("TO") {
		if it.most, err = number(); err != nil {
			return err
		}
	}
	w.skip("TIMES")
	if w.skip("DEPENDING") {
		w.skip("ON")
		if it.countBy = strings.ToUpper(w.next()); it.countBy == "" {
			return errors.New("DEPENDING ON names no field")
		}
	}
	for len(*w) > 0 && !clause((*w)[0]) { // ASCENDING KEY IS a, INDEXED BY i
		w.next()
	}
	if it.most < 1 || it.least > it.most || it.least != it.most && it.countBy == "" {
		return errors.New("the numbers of OCCURS do not make sense")
	}
	return nil
}

// readPicture counts what a picture stores. A picture with signs for people, such as ZZ9.99, is text.
func readPicture(text string) (*picture, error) {
	if text == "" {
		return nil, errors.New("PICTURE is empty")
	}
	p := &picture{number: true}
	after, seenDigit, only := false, false, true // after V; a digit was there; only 9, S, V and P
	for rest := strings.ToUpper(text); rest != ""; {
		c := rest[0]
		n, width := 1, 1
		if strings.HasPrefix(rest, "CR") || strings.HasPrefix(rest, "DB") {
			width = 2
		}
		rest = rest[width:]
		if m := repeated.FindStringSubmatch(rest); m != nil {
			n, _ = strconv.Atoi(m[1])
			rest = rest[len(m[0]):]
			if n < 1 || n > mostRecord {
				return nil, fmt.Errorf("the picture %q has a size that is not possible", clip(text))
			}
		}
		switch c {
		case '9':
			seenDigit = true
			p.size, p.digits = p.size+n, p.digits+n
			if after {
				p.scale += n
			}
		case 'S':
			p.signed = true
		case 'V':
			if after {
				return nil, fmt.Errorf("the picture %q has two points", clip(text))
			}
			after = true
		case 'P': // zeros that are not stored: before the digits they follow the point, after them they come before it
			if seenDigit {
				p.scale -= n
			} else {
				after, p.scale = true, p.scale+n
			}
		case 'X', 'A', 'Z', 'B', '0', '/', ',', '.', '+', '-', '*', '$', 'C', 'D', 'E':
			only = false
			p.size += n * width
		case 'N':
			only, p.national = false, true
			p.size += n
		case 'G':
			return nil, errors.New("pictures with G (double-byte text) cannot be read")
		default:
			return nil, fmt.Errorf("the picture %q cannot be read", clip(text))
		}
		if p.size > mostRecord {
			return nil, fmt.Errorf("the picture %q is too long", clip(text))
		}
	}
	p.number = only
	if only && p.digits == 0 {
		return nil, fmt.Errorf("the picture %q has no digit", clip(text))
	}
	if only && max(p.digits, p.scale, p.digits-p.scale) > 38 {
		return nil, fmt.Errorf("the picture %q has more than 38 digits", clip(text))
	}
	return p, nil
}
