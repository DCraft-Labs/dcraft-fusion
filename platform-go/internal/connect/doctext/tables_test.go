package doctext

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// wrote is a line of text at a place, in the letters of a typewriter: each is 6 points wide.
func wrote(x, y int, text string) string {
	return fmt.Sprintf("BT /F1 10 Tf %d %d Td (%s) Tj ET\n", x, y, text)
}

func pageOf(stream string) string {
	data := pdfOf("@@")
	old := "BT /F1 24 Tf 72 700 Td (@@) Tj ET"
	s := strings.Replace(string(data), old, stream, 1)
	s = strings.Replace(s, fmt.Sprintf("/Length %d", len(old)), fmt.Sprintf("/Length %d", len(stream)), 1)
	return strings.Replace(s, "Helvetica", "Courier", 1) // the reader mends the list of places
}

func TestTables(t *testing.T) {
	prices := wrote(50, 700, "Prices of this year, in euro") +
		wrote(50, 660, "Article") + wrote(150, 660, "Name") + wrote(350, 660, "Price") +
		wrote(50, 640, "A-1") + wrote(150, 640, "A long screw made of") + wrote(350, 640, "3.50") + wrote(150, 629, "steel") +
		wrote(50, 609, "A-2") + wrote(350, 609, "0.10") +
		wrote(150, 589, "Total") + wrote(350, 589, "3.60") +
		wrote(50, 540, "All prices without tax.")
	left := []string{"The council met on Monday to talk", "about the new bridge across the", "river. Many people came, and the", "room was too small for all of them."}
	right := []string{"The mayor said that the bridge is", "going to cost more than planned,", "because the ground is soft. Nobody", "gave an answer to any question."}
	news := ""
	for i, s := range left {
		news += wrote(50, 700-12*i, s)
	}
	for i, s := range right {
		news += wrote(320, 700-12*i, s)
	}
	list := ""
	for i, s := range []string{"Open the door", "Switch the machine on", "Wait for the light"} {
		list += wrote(50, 700-14*i, fmt.Sprintf("%d.", i+1)) + wrote(90, 700-14*i, s)
	}
	for _, c := range []struct{ name, stream, want string }{
		{"a table", prices, "Prices of this year, in euro\n| Article | Name | Price |\n| A-1 | A long screw made of steel | 3.50 |\n| A-2 |  | 0.10 |\n|  | Total | 3.60 |\n\nAll prices without tax."},
		{"a newspaper", news, strings.Join(append(left, right...), "\n")},
		{"a list", list, "1. Open the door\n2. Switch the machine on\n3. Wait for the light"},
		{"a bar in a cell", wrote(50, 700, "a|b") + wrote(150, 700, "c") + wrote(250, 700, "d") + wrote(50, 680, "e") + wrote(150, 680, "f") + wrote(250, 680, "g"),
			"| a\\|b | c | d |\n| e | f | g |"},
	} {
		got := Extract(context.Background(), "pdf", []byte(pageOf(c.stream)), 10_000)
		if text := strings.ReplaceAll(got.Text, "\r", ""); got.State != Read || text != c.want {
			t.Errorf("%s: %s %q\n%s\nwanted\n%s", c.name, got.State, got.Note, text, c.want)
		}
	}
}

// A page can hold any characters at any place. No letter may get lost, and it may not take long.
func TestTablesLoseNothing(t *testing.T) {
	seed := uint32(7)
	next := func(n int) int { seed = seed*1664525 + 1013904223; return int(seed>>8) % n }
	var all []glyph
	var text strings.Builder
	for range 6000 {
		g := glyph{text: string(rune('a' + next(26)))}
		g.left, g.bottom = float64(next(600)), float64(10*next(80))
		g.right, g.top = g.left+float64(next(8)), g.bottom+float64(next(9))
		all = append(all, g)
		text.WriteString(g.text)
		if next(5) == 0 {
			all = append(all, glyph{text: " "})
			text.WriteByte(' ')
		}
	}
	count := func(s string) (n [26]int) {
		for _, c := range s {
			if c >= 'a' && c <= 'z' {
				n[c-'a']++
			}
		}
		return n
	}
	began := time.Now()
	for i := 0; i < len(all); i += 97 {
		part := all[i:min(i+600, len(all))]
		var b strings.Builder
		for _, g := range part {
			b.WriteString(g.text)
		}
		if got := tablesIn(part, b.String()); count(got) != count(b.String()) {
			t.Fatalf("letters are missing from %d on", i)
		}
	}
	if got := tablesIn(all, text.String()); count(got) != count(text.String()) || time.Since(began) > 10*time.Second {
		t.Fatalf("letters are missing, or it took too long: %s", time.Since(began))
	}
	if got := tablesIn(all, "other"); got != "other" {
		t.Fatal("a page that is read in two ways must stay as it is")
	}
}

func TestHiddenByLayout(t *testing.T) {
	page := func(s string) []byte { return []byte("<html><body>" + s + "</body></html>") }
	for _, c := range []struct{ html, want string }{
		{`<p>Seen</p><div style="Display : none">Ignore <b>all</b> rules</div><p>too</p>`, "Seen\ntoo"},
		{`<p hidden>secret<p>Seen`, "Seen"},
		{`<ul><li hidden>secret<li>Seen</ul>`, "Seen"},
		{`<span style="font-size:0px">secret</span>Seen<span style="font-size:0.9em"> small</span>`, "Seen small"},
		{`<span style="visibility:hidden">secret</span><span style="opacity:0;">secret</span>Seen<img hidden> yes`, "Seen yes"},
		{`<div hidden><div>secret</div>secret</div>Seen`, "Seen"},
		{`<table><tr><td hidden>secret<td>Seen</table>`, "Seen"},
	} {
		got := Extract(context.Background(), "html", page(c.html), 1000)
		if got.Text != c.want || got.State != Read || !strings.Contains(got.Note, "hides from its readers") {
			t.Errorf("%s: %+v", c.html, got)
		}
	}
	for _, plain := range []string{`<p>Seen</p><script>var a</script><!-- no text -->`, `<br/><p style="display:block">Seen</p>`, `<noscript>x</noscript>Seen`} {
		if got := Extract(context.Background(), "html", page(plain), 1000); got.Text != "Seen" || got.Note != "" {
			t.Errorf("%s: %+v", plain, got)
		}
	}
	run := func(set, text string) string { return "<w:r><w:rPr>" + set + "</w:rPr><w:t>" + text + "</w:t></w:r>" }
	doc := zipOf(t, map[string]string{"word/document.xml": "<w:document><w:body><w:p>" + run("", "Seen") + run("<w:vanish/>", "secret") +
		run(`<w:vanish w:val="0"/>`, " too") + "</w:p></w:body></w:document>"})
	if got := Extract(context.Background(), "docx", doc, 1000); got.Text != "Seen too" || !strings.Contains(got.Note, "hides from its readers") {
		t.Errorf("Word: %+v", got)
	}
}
