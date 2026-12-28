package doctext

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// parts are the files inside a packed document, with one common limit for what is unpacked.
type parts struct {
	files map[string]*zip.File
	names []string
	left  int64
	ctx   context.Context
}

func unpack(ctx context.Context, data []byte) (*parts, error) {
	if bytes.HasPrefix(data, []byte{0xD0, 0xCF, 0x11, 0xE0}) { // Office wraps protected files like this
		return nil, errLocked
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	p := &parts{files: map[string]*zip.File{}, left: unpackCap, ctx: ctx}
	for _, f := range z.File {
		p.files[f.Name] = f
		p.names = append(p.names, f.Name)
	}
	return p, nil
}

// limited counts what is unpacked and stops when the time is over.
type limited struct {
	r io.Reader
	p *parts
}

func (l limited) Read(b []byte) (int, error) {
	if err := l.p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := l.r.Read(b)
	if l.p.left -= int64(n); l.p.left < 0 {
		return 0, errUnpacked
	}
	return n, err
}

func (p *parts) open(name string) (io.Reader, func(), error) {
	f, ok := p.files[name]
	if !ok {
		return nil, nil, errors.New("a part is missing")
	}
	r, err := f.Open()
	if err != nil {
		return nil, nil, err
	}
	return limited{r, p}, func() { r.Close() }, nil
}

var number = regexp.MustCompile(`(\d+)\.\w+$`)

// like lists the parts with a prefix and suffix, slide2 before slide10.
func (p *parts) like(prefix, suffix string) []string {
	var out []string
	for _, n := range p.names {
		if strings.HasPrefix(n, prefix) && strings.HasSuffix(n, suffix) {
			out = append(out, n)
		}
	}
	at := func(s string) int {
		if m := number.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			return n
		}
		return 0
	}
	slices.SortStableFunc(out, func(a, b string) int {
		if d := at(a) - at(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	return out
}

// walk calls on for every piece of an XML part, with the names of the open elements.
func (p *parts) walk(name string, on func(t xml.Token, open []string) error) error {
	r, done, err := p.open(name)
	if err != nil {
		return err
	}
	defer done()
	d := xml.NewDecoder(r)
	d.Strict = false
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	var open []string
	for {
		t, err := d.RawToken()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch e := t.(type) {
		case xml.StartElement:
			if len(open) > 1000 {
				return errors.New("nested too deeply")
			}
			open = append(open, e.Name.Local)
			err = on(t, open)
		case xml.EndElement:
			err = on(t, open)
			if len(open) > 0 {
				open = open[:len(open)-1]
			}
		case xml.CharData:
			err = on(t, open)
		}
		if err != nil {
			return err
		}
	}
}

func top(open []string) string {
	if len(open) == 0 {
		return ""
	}
	return open[len(open)-1]
}

func attr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func word(ctx context.Context, data []byte, out *sink) error {
	p, err := unpack(ctx, data)
	if err != nil {
		return err
	}
	for i, name := range []string{"word/document.xml", "word/footnotes.xml", "word/endnotes.xml"} {
		if i > 0 && p.files[name] == nil {
			continue
		}
		if err := p.walk(name, office(out)); err != nil {
			return err
		}
	}
	return nil
}

func slides(ctx context.Context, data []byte, out *sink) error {
	p, err := unpack(ctx, data)
	if err != nil {
		return err
	}
	names := append(p.like("ppt/slides/slide", ".xml"), p.like("ppt/notesSlides/notesSlide", ".xml")...)
	if len(names) == 0 {
		return errors.New("no slides")
	}
	for _, name := range names {
		if err := p.walk(name, office(out)); err != nil {
			return err
		}
		if err := out.gap('\n'); err != nil {
			return err
		}
	}
	return nil
}

// office reads the paragraphs of Word and PowerPoint. Deleted text has another element name.
// Text that Word is told to hide is left out.
func office(out *sink) func(xml.Token, []string) error {
	hidden := false // the present run
	return func(t xml.Token, open []string) error {
		switch e := t.(type) {
		case xml.CharData:
			if top(open) == "t" {
				if hidden {
					out.unseen = out.unseen || len(bytes.TrimSpace(e)) > 0
					return nil
				}
				return out.add(string(e))
			}
		case xml.StartElement:
			switch e.Name.Local {
			case "r":
				hidden = false
			case "vanish":
				if n := len(open); n > 2 && open[n-2] == "rPr" && open[n-3] == "r" {
					v := attr(e, "val")
					hidden = v != "0" && v != "false" && v != "off"
				}
			case "tab":
				return out.gap('\t')
			case "br", "cr":
				return out.add("\n")
			}
		case xml.EndElement:
			switch e.Name.Local {
			case "p":
				if slices.Contains(open, "tc") {
					return out.gap(' ')
				}
				return out.gap('\n')
			case "tc":
				return out.gap('\t')
			case "tr":
				return out.gap('\n')
			}
		}
		return nil
	}
}

func sheets(ctx context.Context, data []byte, out *sink) error {
	p, err := unpack(ctx, data)
	if err != nil {
		return err
	}
	var shared []string
	if p.files["xl/sharedStrings.xml"] != nil {
		var one strings.Builder
		size := 0
		err := p.walk("xl/sharedStrings.xml", func(t xml.Token, open []string) error {
			switch e := t.(type) {
			case xml.CharData:
				if top(open) == "t" && !slices.Contains(open, "rPh") {
					if size += len(e); size > 64<<20 {
						return errUnpacked
					}
					one.Write(e)
				}
			case xml.EndElement:
				if e.Name.Local == "si" {
					shared = append(shared, one.String())
					one.Reset()
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	names := p.like("xl/worksheets/sheet", ".xml")
	if len(names) == 0 {
		return errors.New("no sheets")
	}
	for _, name := range names {
		kind := ""
		var value strings.Builder
		err := p.walk(name, func(t xml.Token, open []string) error {
			switch e := t.(type) {
			case xml.StartElement:
				if e.Name.Local == "c" {
					kind = attr(e, "t")
					value.Reset()
				}
			case xml.CharData:
				if in := top(open); in == "v" || in == "t" {
					value.Write(e)
				}
			case xml.EndElement:
				switch e.Name.Local {
				case "c":
					text := value.String()
					if kind == "s" {
						i, err := strconv.Atoi(strings.TrimSpace(text))
						if err != nil || i < 0 || i >= len(shared) {
							return nil
						}
						text = shared[i]
					}
					if err := out.add(text); err != nil {
						return err
					}
					return out.gap('\t')
				case "row":
					return out.gap2('\n')
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// gap2 ends a line also after an empty cell.
func (s *sink) gap2(c byte) error {
	if s.last == '\n' || s.last == 0 {
		return nil
	}
	return s.add(string(c))
}

// open reads the OpenDocument formats: text is only what stands in paragraphs and headings.
func open(ctx context.Context, data []byte, out *sink) error {
	p, err := unpack(ctx, data)
	if err != nil {
		return err
	}
	return p.walk("content.xml", func(t xml.Token, open []string) error {
		inside := slices.Contains(open, "p") || slices.Contains(open, "h")
		switch e := t.(type) {
		case xml.CharData:
			if inside && !slices.Contains(open, "tracked-changes") {
				return out.add(string(e))
			}
		case xml.StartElement:
			switch {
			case !inside:
			case e.Name.Local == "tab":
				return out.gap('\t')
			case e.Name.Local == "s":
				return out.add(" ")
			case e.Name.Local == "line-break":
				return out.add("\n")
			}
		case xml.EndElement:
			switch e.Name.Local {
			case "p", "h":
				if slices.Contains(open, "table-cell") {
					return out.gap('\t')
				}
				return out.gap('\n')
			case "table-row":
				return out.gap('\n')
			}
		}
		return nil
	})
}

func book(ctx context.Context, data []byte, out *sink) error {
	p, err := unpack(ctx, data)
	if err != nil {
		return err
	}
	found := false
	for _, name := range p.like("", "") {
		if !strings.HasSuffix(name, "html") && !strings.HasSuffix(name, ".htm") {
			continue
		}
		r, done, err := p.open(name)
		if err != nil {
			return err
		}
		found = true
		err = hyperFrom(r, out)
		done()
		if err != nil {
			return err
		}
	}
	if !found {
		return errors.New("no pages")
	}
	return nil
}
