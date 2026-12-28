package doctext

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/text/encoding/charmap"
)

func hyper(_ context.Context, data []byte, out *sink) error {
	return hyperFrom(strings.NewReader(decode(data)), out)
}

func hyperFrom(r io.Reader, out *sink) error {
	z := html.NewTokenizer(r)
	z.SetMaxBuf(8 << 20)
	var in elements
	for {
		switch kind := z.Next(); kind {
		case html.ErrorToken:
			if z.Err() == io.EOF {
				return nil
			}
			return z.Err()
		case html.TextToken:
			text := strings.Join(strings.Fields(string(z.Text())), " ")
			if text == "" {
				continue
			}
			if in.hidden > 0 {
				out.unseen = out.unseen || in.secret()
				continue
			}
			if out.last != 0 && out.last != '\n' && out.last != ' ' {
				text = " " + text
			}
			if err := out.add(text); err != nil {
				return err
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, more := z.TagName()
			a := atom.Lookup(name)
			tag := element{name: string(name)}
			switch a {
			case atom.Script, atom.Style, atom.Template, atom.Noscript:
				tag.hidden = true
			default:
				for more {
					var key, value []byte
					key, value, more = z.TagAttr()
					if unshown(string(key), string(value)) {
						tag.hidden, tag.secret = true, true
					}
				}
			}
			if kind == html.StartTagToken || !tag.secret {
				in.open(tag, a)
			}
			if a == atom.Br && in.hidden == 0 {
				if err := out.add("\n"); err != nil {
					return err
				}
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			a := atom.Lookup(name)
			in.close(string(name))
			switch a {
			case atom.P, atom.Div, atom.Li, atom.Tr, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Title,
				atom.Section, atom.Article, atom.Table, atom.Pre, atom.Blockquote, atom.Header, atom.Footer:
				if err := out.gap('\n'); err != nil {
					return err
				}
			}
		}
	}
}

// Parts of an RTF file that are not its text.
var unseen = map[string]bool{"fonttbl": true, "colortbl": true, "stylesheet": true, "info": true, "pict": true, "object": true,
	"header": true, "footer": true, "themedata": true, "datastore": true, "listtable": true, "listoverridetable": true, "generator": true}

func rich(ctx context.Context, data []byte, out *sink) error {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte(`{\rtf`)) {
		return io.ErrUnexpectedEOF
	}
	type group struct {
		skip bool
		uc   int // how many characters follow \u for old readers
	}
	stack, now, pass := []group{}, group{uc: 1}, 0
	put := func(s string) error {
		if now.skip {
			return nil
		}
		if pass > 0 {
			pass--
			return nil
		}
		return out.add(s)
	}
	for i := 0; i < len(data); {
		if i%4096 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		c := data[i]
		i++
		var err error
		switch {
		case c == '{':
			if len(stack) > 10_000 {
				return io.ErrUnexpectedEOF
			}
			stack = append(stack, now)
		case c == '}':
			if len(stack) == 0 {
				return nil
			}
			now, stack, pass = stack[len(stack)-1], stack[:len(stack)-1], 0
		case c == '\r' || c == '\n':
		case c != '\\':
			err = put(string(charmap.Windows1252.DecodeByte(c)))
		case i >= len(data):
			return nil
		case data[i] == '\'':
			if i+2 < len(data) {
				if n, bad := strconv.ParseUint(string(data[i+1:i+3]), 16, 8); bad == nil {
					err = put(string(charmap.Windows1252.DecodeByte(byte(n))))
				}
			}
			i += 3
		case data[i] == '*':
			now.skip = true
			i++
		case data[i] < 'a' || data[i] > 'z':
			if strings.IndexByte(`\{}`, data[i]) >= 0 {
				err = put(string(data[i]))
			} else if data[i] == '~' {
				err = put(" ")
			}
			i++
		default:
			from := i
			for i < len(data) && data[i] >= 'a' && data[i] <= 'z' {
				i++
			}
			name, digits := string(data[from:i]), i
			for i < len(data) && (data[i] >= '0' && data[i] <= '9' || i == digits && data[i] == '-') {
				i++
			}
			n, _ := strconv.Atoi(string(data[digits:i]))
			if i < len(data) && data[i] == ' ' {
				i++
			}
			switch {
			case unseen[name]:
				now.skip = true
			case name == "bin":
				i += max(0, n)
			case name == "uc":
				now.uc = n
			case name == "u":
				pass = 0
				if n < 0 {
					n += 65536
				}
				err = put(string(rune(n)))
				pass = now.uc
			case name == "par" || name == "line" || name == "row":
				err = put("\n")
			case name == "tab" || name == "cell":
				err = put("\t")
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
