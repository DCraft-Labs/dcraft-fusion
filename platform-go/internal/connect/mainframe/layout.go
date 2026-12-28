package mainframe

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// settle gives usages and signs to what lies below, joins views with what they redefine, and checks
// what a record needs to be read.
func (it *item) settle() error {
	for i, b := range it.below {
		if b.usage == inherit {
			b.usage = it.usage
		}
		if !b.signSet {
			b.leading, b.separate, b.signSet = it.leading, it.separate, it.signSet
		}
		fail := func(format string, args ...any) error {
			return fmt.Errorf("line %d: "+format, append([]any{b.line}, args...)...)
		}
		if b.redefines != "" {
			for j := i - 1; j >= 0 && b.view == nil; j-- {
				if it.below[j].name == b.redefines {
					b.view = it.below[j]
				}
			}
			if b.view == nil {
				return fail("%s redefines %s, which does not stand before it on the same level", b.name, b.redefines)
			}
			for b.view.view != nil {
				b.view = b.view.view
			}
		} else if it.level == 0 && b.level == 1 && i > 0 {
			b.view = it.below[0] // several records of one file take the same place
		}
		if b.view != nil {
			b.view.redefined = true
			if b.countBy != "" || b.view.varies() {
				return fail("a field that is redefined cannot have a changing size (DEPENDING ON)")
			}
		}
		if err := b.fits(); err != nil {
			return fail("%s: %w", b.shown(), err)
		}
		if err := b.settle(); err != nil {
			return err
		}
		if b.view != nil && b.varies() {
			return fail("a field that redefines another one cannot have a changing size (DEPENDING ON)")
		}
	}
	return nil
}

func (it *item) shown() string {
	if it.name == "" {
		return "FILLER"
	}
	return it.name
}

func (it *item) fits() error {
	if !it.elementary() {
		return nil
	}
	switch it.usage {
	case float32s, float64s:
		if it.pic != nil {
			return errors.New("COMP-1 and COMP-2 have no picture")
		}
		return nil
	}
	if it.pic == nil {
		return errors.New("it has neither a picture nor fields below it")
	}
	if it.usage == national && it.pic.number {
		return errors.New("numbers in national characters cannot be read")
	}
	if (it.usage == binary || it.usage == packed) && !it.pic.number {
		return errors.New("a number needs a picture of 9, S, V and P")
	}
	if it.usage == binary && it.pic.digits > 18 {
		return errors.New("a binary number has at most 18 digits")
	}
	return nil
}

func (it *item) varies() bool {
	return it.countBy != "" || slices.ContainsFunc(it.below, (*item).varies)
}

// one is the size of an item, once.
func (it *item) one() int {
	if !it.elementary() {
		n := 0
		for _, b := range it.below {
			if b.view == nil {
				n += b.room()
			}
		}
		return n
	}
	switch it.usage {
	case float32s:
		return 4
	case float64s:
		return 8
	case packed:
		return it.pic.digits/2 + 1
	case binary:
		switch {
		case it.pic.digits <= 4:
			return 2
		case it.pic.digits <= 9:
			return 4
		}
		return 8
	}
	n := it.pic.size
	if it.pic.national || it.usage == national {
		n *= 2
	}
	if it.pic.number && it.pic.signed && it.separate {
		n++
	}
	return n
}

// room is the most that an item takes. A view with level 01 may be longer than the first record.
func (it *item) room() int {
	n := it.one() * max(it.most, 1)
	if it.parent != nil && it.parent.level == 0 && it.redefined {
		for _, b := range it.parent.below {
			if b.view == it {
				n = max(n, b.one()*max(b.most, 1))
			}
		}
	}
	return n
}

// check walks over the sizes. It stops early, so that many OCCURS inside each other cost nothing.
func (it *item) check(times int) (size, elements int, err error) {
	times *= max(it.most, 1)
	if times > mostElements {
		return 0, 0, fmt.Errorf("line %d: the tables of the record hold more than %d values", it.line, mostElements)
	}
	if it.elementary() {
		size, elements = it.one(), 1
	}
	for _, b := range it.below {
		s, e, err := b.check(times)
		if err != nil {
			return 0, 0, err
		}
		if b.view == nil {
			size += s
		} else if it.level != 0 && s > b.view.one()*max(b.view.most, 1) {
			return 0, 0, fmt.Errorf("line %d: %s is longer than %s, which it redefines", b.line, b.shown(), b.view.shown())
		}
		elements += e
	}
	if size, elements = size*max(it.most, 1), elements*max(it.most, 1); size > mostRecord || elements > mostElements {
		return 0, 0, fmt.Errorf("line %d: the record is longer than %d bytes or has more than %d values", it.line, mostRecord, mostElements)
	}
	return size, elements, nil
}

// columnsOf lists what becomes a column: every named field, and a table (OCCURS) as one list.
func (it *item) columnsOf(out *[]*item) {
	for _, b := range it.below {
		switch {
		case b.most > 0:
			if b.name != "" || b.named() {
				*out = append(*out, b)
			}
		case !b.elementary():
			b.columnsOf(out)
		case b.name != "":
			*out = append(*out, b)
		}
	}
}

func (it *item) named() bool {
	return slices.ContainsFunc(it.below, func(b *item) bool { return b.name != "" || b.named() })
}

func plain(name string) string { return strings.ToLower(strings.ReplaceAll(name, "-", "_")) }

// giveNames makes each column name unique: a name that two groups use gets the names of the groups before it.
func giveNames(columns []*item) error {
	parts := map[*item]int{}
	for {
		used, again := map[string][]*item{}, false
		for _, c := range columns {
			c.column = c.path(parts[c] + 1)
			used[c.column] = append(used[c.column], c)
		}
		for name, same := range used {
			if len(same) < 2 {
				continue
			}
			for _, c := range same {
				if c.path(parts[c]+2) == c.column {
					return fmt.Errorf("two fields are called %s. Give one another name in the copybook: the file does not hold the names", name)
				}
				parts[c]++
			}
			again = true
		}
		if !again {
			return nil
		}
	}
}

// path is the name with the names of n-1 groups above it.
func (it *item) path(n int) string {
	var names []string
	for at := it; at != nil && at.level > 0 && len(names) < n; at = at.parent {
		if at.name != "" {
			names = append(names, plain(at.name))
		} else if at == it {
			names = append(names, "list")
		}
	}
	slices.Reverse(names)
	return strings.Join(names, "_")
}

// find looks for a field by its COBOL name.
func (it *item) find(name string) []*item {
	var out []*item
	for _, b := range it.below {
		if b.name == name {
			out = append(out, b)
		}
		out = append(out, b.find(name)...)
	}
	return out
}
