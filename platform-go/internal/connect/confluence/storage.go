package confluence

import (
	"context"
	"encoding/xml"
	"io"
	"strings"

	"dcraft/platform/internal/connect/doctext"
)

// The storage format is what people wrote, as XHTML with elements for macros and links.
// https://confluence.atlassian.com/doc/confluence-storage-format-790796544.html
//
// It is read on purpose instead of the rendered page: rendering fills in what macros show, such as
// a part of another page, with the rights of our login. Readers of this page may not see that.

// Elements whose content is not text of the page.
var unseen = map[string]bool{"ac:parameter": true, "ac:adf-attribute": true, "ac:adf-fallback": true, "ac:placeholder": true, "ac:task-id": true,
	"ac:task-uuid": true, "ac:task-status": true, "script": true, "style": true}

var lines = map[string]bool{"p": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "li": true, "tr": true, "div": true, "pre": true,
	"blockquote": true, "table": true, "ac:structured-macro": true, "ac:plain-text-body": true, "ac:rich-text-body": true, "ac:task": true,
	"ac:task-body": true, "ac:layout-cell": true, "ac:adf-content": true}

func attr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Space+":"+a.Name.Local == name || a.Name.Space == "" && a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func tag(n xml.Name) string {
	if n.Space == "" {
		return n.Local
	}
	return n.Space + ":" + n.Local
}

// plainText takes the text out of the storage format. ok is false when it is not well formed.
func plainText(body string) (text string, ok bool) {
	d := xml.NewDecoder(strings.NewReader("<x>" + body + "</x>"))
	d.Strict, d.Entity = false, xml.HTMLEntity
	var b strings.Builder
	hidden, exact := 0, 0 // depth inside elements that are not shown, or whose spaces count
	link, title := -1, "" // where the text of an open link begins, and what it leads to
	last := byte('\n')
	put := func(s string) {
		if s != "" {
			b.WriteString(s)
			last = s[len(s)-1]
		}
	}
	line := func() {
		if last != '\n' {
			put("\n")
		}
	}
	for {
		t, err := d.Token()
		if err == io.EOF {
			return strings.TrimSpace(b.String()), true
		}
		if err != nil {
			return "", false
		}
		switch t := t.(type) {
		case xml.StartElement:
			name := tag(t.Name)
			if hidden > 0 || unseen[name] && !(name == "ac:parameter" && attr(t, "ac:name") == "title") {
				hidden++
				continue
			}
			switch name {
			case "ac:plain-text-body", "pre":
				exact++
				line()
			case "br":
				put("\n")
			case "time":
				put(attr(t, "datetime"))
			case "ac:emoticon":
				put(attr(t, "ac:emoji-fallback"))
			case "ac:link":
				link, title = b.Len(), ""
			case "ri:page", "ri:blog-post":
				title = attr(t, "ri:content-title")
			case "ri:attachment":
				title = attr(t, "ri:filename")
			}
		case xml.EndElement:
			if hidden > 0 {
				hidden--
				continue
			}
			switch name := tag(t.Name); {
			case name == "ac:link":
				if link == b.Len() { // a link without own words shows the title of its page
					put(title)
				}
				link = -1
			case name == "td" || name == "th":
				put("\t")
			case name == "ac:parameter", lines[name]:
				if name == "ac:plain-text-body" || name == "pre" {
					exact--
				}
				line()
			}
		case xml.CharData:
			if hidden > 0 {
				continue
			}
			s := string(t)
			if exact == 0 {
				words := strings.Join(strings.Fields(s), " ")
				if words != "" && strings.TrimLeft(s, " \n\t\r\u00a0") != s && last != '\n' && last != ' ' && last != '\t' {
					words = " " + words
				}
				if words != "" && strings.TrimRight(s, " \n\t\r\u00a0") != s {
					words += " "
				} else if words == "" && s != "" && last != '\n' && last != ' ' && last != '\t' {
					words = " "
				}
				s = words
			}
			put(s)
		}
	}
}

// readable returns the text of a body. What cannot be read as storage format is read as HTML.
func readable(ctx context.Context, body string, limit int) string {
	if text, ok := plainText(body); ok {
		return text
	}
	return doctext.Extract(ctx, "html", []byte(body), limit).Text
}
