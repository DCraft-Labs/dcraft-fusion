package oracle

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"
)

// literal is a value as LogMiner writes it: text, or the bytes of the column as hexadecimal.
type literal struct {
	text string
	raw  bool // HEXTORAW(...)
	null bool
	odd  bool // something we do not need to understand, such as EMPTY_CLOB()
}

// touched tells which row a line of the log is about: the values its columns had before and got.
type touched struct {
	before, after map[string]literal
}

// parseRedo reads the SQL that LogMiner writes for one change. Only the columns in want are kept,
// so that no other value of the row stays in memory.
//
//	insert into "S"."T"("A","B") values ('1',TO_DATE(...))
//	update "S"."T" a set a."B" = '2' where a."A" = '1' and a."B" IS NULL and ROWID = '...'
//	delete from "S"."T" where ...
//	... select "C" into loc_c from "S"."T" where "A" = '1' for update; ...   (large objects, XML)
func parseRedo(sql string, want map[string]bool) (touched, error) {
	p := &parser{s: sql}
	out := touched{before: map[string]literal{}, after: map[string]literal{}}
	switch word := strings.ToLower(p.word()); word {
	case "insert":
		return out, p.insert(want, out.after)
	case "update":
		if !p.find("set") {
			return out, errRedo
		}
		if err := p.pairs(want, out.after, ","); err != nil {
			return out, err
		}
		if strings.ToLower(p.word()) != "where" {
			return out, errRedo
		}
		return out, p.pairs(want, out.before, "and")
	case "delete", "declare", "xml":
		if word != "delete" && !p.find("select") {
			return out, errRedo
		}
		if !p.find("where") {
			return out, errRedo
		}
		return out, p.pairs(want, out.before, "and")
	}
	return out, errRedo
}

// errRedo has no details on purpose: the text of the log holds values from rows.
var errRedo = errors.New("a line of the redo log has a form that this version does not know")

type parser struct {
	s string
	i int
}

func (p *parser) space() {
	for p.i < len(p.s) && strings.IndexByte(" \t\r\n", p.s[p.i]) >= 0 {
		p.i++
	}
}

func isWord(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '$' || b == '#' || b == '.' || b == '-' || b == '+'
}

// word returns the next word without quotes, or "".
func (p *parser) word() string {
	p.space()
	from := p.i
	for p.i < len(p.s) && isWord(p.s[p.i]) {
		p.i++
	}
	return p.s[from:p.i]
}

func (p *parser) peek(b byte) bool { p.space(); return p.i < len(p.s) && p.s[p.i] == b }

func (p *parser) take(b byte) bool {
	if p.peek(b) {
		p.i++
		return true
	}
	return false
}

// quoted reads a text or name in quotes. Inside, a doubled quote stands for one.
func (p *parser) quoted(q byte) (string, bool) {
	if !p.take(q) {
		return "", false
	}
	var b strings.Builder
	for {
		n := strings.IndexByte(p.s[p.i:], q)
		if n < 0 {
			return "", false
		}
		b.WriteString(p.s[p.i : p.i+n])
		p.i += n + 1
		if p.i >= len(p.s) || p.s[p.i] != q {
			return b.String(), true
		}
		b.WriteByte(q)
		p.i++
	}
}

// find moves behind the next word that is not inside quotes.
func (p *parser) find(word string) bool {
	for p.i < len(p.s) {
		switch p.space(); {
		case p.i >= len(p.s):
			return false
		case p.s[p.i] == '\'' || p.s[p.i] == '"':
			if _, ok := p.quoted(p.s[p.i]); !ok {
				return false
			}
		case isWord(p.s[p.i]):
			if strings.EqualFold(p.word(), word) {
				return true
			}
		default:
			p.i++
		}
	}
	return false
}

// name reads "COLUMN" or a."COLUMN".
func (p *parser) name() (string, bool) {
	if !p.peek('"') {
		p.word() // the alias and its dot, or ROWID
	}
	return p.quoted('"')
}

func (p *parser) insert(want map[string]bool, out map[string]literal) error {
	for !p.peek('(') { // into "S"."T"
		if p.word() == "" && !p.take('.') {
			if _, ok := p.quoted('"'); !ok {
				return errRedo
			}
		}
	}
	p.take('(')
	var names []string
	for {
		name, ok := p.name()
		if !ok {
			return errRedo
		}
		if names = append(names, name); !p.take(',') {
			break
		}
	}
	if !p.take(')') || !strings.EqualFold(p.word(), "values") || !p.take('(') {
		return errRedo
	}
	for i, name := range names {
		v, err := p.value()
		if err != nil {
			return err
		}
		if want[name] {
			out[name] = v
		}
		if i < len(names)-1 && !p.take(',') {
			return errRedo
		}
	}
	if !p.take(')') {
		return errRedo
	}
	return nil
}

// pairs reads "A" = value, separated by a comma or "and".
func (p *parser) pairs(want map[string]bool, out map[string]literal, between string) error {
	for {
		p.space()
		start := p.i
		name, ok := p.name()
		if !ok {
			p.i = start
			if w := strings.ToUpper(p.word()); w != "ROWID" && !strings.HasSuffix(w, ".ROWID") {
				return errRedo
			}
			name = "" // the address of the row
		}
		var v literal
		if p.take('=') {
			var err error
			if v, err = p.value(); err != nil {
				return err
			}
		} else if strings.EqualFold(p.word(), "is") && strings.EqualFold(p.word(), "null") {
			v.null = true
		} else {
			return errRedo
		}
		if name != "" && want[name] {
			out[name] = v
		}
		if between == "," {
			if !p.take(',') {
				return nil
			}
			continue
		}
		start = p.i
		if !strings.EqualFold(p.word(), between) {
			p.i = start
			return nil
		}
	}
}

func (p *parser) value() (literal, error) {
	if p.peek('\'') {
		text, ok := p.quoted('\'')
		if !ok {
			return literal{}, errRedo
		}
		return literal{text: text}, nil
	}
	word := strings.ToUpper(p.word())
	if word == "NULL" {
		return literal{null: true}, nil
	}
	if word == "" {
		return literal{}, errRedo
	}
	if word == "UNSUPPORTED" { // "Unsupported Type"
		p.word()
		return literal{odd: true}, nil
	}
	if !p.take('(') {
		return literal{text: word}, nil // a number without quotes
	}
	out := literal{odd: true}
	if text, ok := p.quoted('\''); ok {
		switch word {
		case "TO_DATE", "TO_TIMESTAMP", "TO_TIMESTAMP_TZ":
			out = literal{text: text}
		case "HEXTORAW":
			out = literal{text: text, raw: true}
		case "UNISTR":
			plain, err := unistr(text)
			if err != nil {
				return out, err
			}
			out = literal{text: plain}
		}
	}
	for depth := 1; depth > 0; { // the format, or parts of a function we do not need
		switch p.space(); {
		case p.i >= len(p.s):
			return out, errRedo
		case p.s[p.i] == '\'':
			if _, ok := p.quoted('\''); !ok {
				return out, errRedo
			}
			continue
		case p.s[p.i] == '(':
			depth++
		case p.s[p.i] == ')':
			depth--
		}
		p.i++
	}
	return out, nil
}

// unistr undoes the escapes of UNISTR: \65E5 is one UTF-16 unit and \\ a backslash.
func unistr(s string) (string, error) {
	var units []uint16
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			n := strings.IndexByte(s[i:], '\\')
			if n < 0 {
				n = len(s) - i
			}
			units = append(units, utf16.Encode([]rune(s[i:i+n]))...)
			i += n
			continue
		}
		if strings.HasPrefix(s[i:], `\\`) {
			units, i = append(units, '\\'), i+2
			continue
		}
		var u uint16
		if len(s) < i+5 {
			return "", errRedo
		}
		if _, err := fmt.Sscanf(s[i+1:i+5], "%04x", &u); err != nil {
			return "", errRedo
		}
		units, i = append(units, u), i+5
	}
	return string(utf16.Decode(units)), nil
}
