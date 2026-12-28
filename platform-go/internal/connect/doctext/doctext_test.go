package doctext

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
)

func zipOf(t *testing.T, parts map[string]string) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, body := range parts {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	_ = z.Close()
	return b.Bytes()
}

func pdfOf(text string) []byte {
	var b bytes.Buffer
	var at []int
	add := func(s string) { at = append(at, b.Len()); fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(at), s) }
	b.WriteString("%PDF-1.4\n")
	stream := "BT /F1 24 Tf 72 700 Td (" + text + ") Tj ET"
	add("<</Type/Catalog/Pages 2 0 R>>")
	add("<</Type/Pages/Kids[3 0 R]/Count 1>>")
	add("<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>")
	add(fmt.Sprintf("<</Length %d>>\nstream\n%s\nendstream", len(stream), stream))
	add("<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>")
	start := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(at)+1)
	for _, o := range at {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF", len(at)+1, start)
	return b.Bytes()
}

// pdfPagesOf makes one page per word: "text", "scan" (a picture) or "blank".
func pdfPagesOf(kinds ...string) []byte {
	var b bytes.Buffer
	var at []int
	add := func(s string) { at = append(at, b.Len()); fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(at), s) }
	b.WriteString("%PDF-1.4\n")
	kids := ""
	for i := range kinds {
		kids += fmt.Sprintf("%d 0 R ", 5+2*i)
	}
	add("<</Type/Catalog/Pages 2 0 R>>")
	add(fmt.Sprintf("<</Type/Pages/Kids[%s]/Count %d>>", kids, len(kinds)))
	add("<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>")
	add("<</Type/XObject/Subtype/Image/Width 1/Height 1/ColorSpace/DeviceGray/BitsPerComponent 8/Length 1>>\nstream\nA\nendstream")
	for i, kind := range kinds {
		add(fmt.Sprintf("<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Contents %d 0 R/Resources<</Font<</F1 3 0 R>>/XObject<</I 4 0 R>>>>>>", 6+2*i))
		stream := map[string]string{"text": "BT /F1 24 Tf 72 700 Td (Hello) Tj ET", "scan": "q 600 0 0 700 0 0 cm /I Do Q"}[kind]
		add(fmt.Sprintf("<</Length %d>>\nstream\n%s\nendstream", len(stream), stream))
	}
	start := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(at)+1)
	for _, o := range at {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF", len(at)+1, start)
	return b.Bytes()
}

func TestScans(t *testing.T) {
	for _, c := range []struct {
		pages             []string
		state, note, text string
	}{
		{[]string{"text", "blank"}, Read, "", "Hello"},
		{[]string{"scan", "scan"}, NoText, "no text found: the pages are pictures", ""},
		{[]string{"text", "scan", "blank"}, Partly, "no text, or only a few letters, found on 1 of 3 pages", "Hello"},
		{[]string{"blank"}, NoText, "no text found", ""},
	} {
		got := Extract(context.Background(), "pdf", pdfPagesOf(c.pages...), 1000)
		if got.State != c.state || !strings.HasPrefix(got.Note, c.note) || got.Text != c.text {
			t.Errorf("%v: %+v", c.pages, got)
		}
	}
	if got := Unread("letter.JPG", ""); got.State != NoText {
		t.Errorf("a photo: %+v", got)
	}
	if got := Unread("x.zip", "application/zip"); got.State != Unsupported {
		t.Errorf("an archive: %+v", got)
	}
}

func TestFormats(t *testing.T) {
	docx := zipOf(t, map[string]string{"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Hello</w:t></w:r></w:p><w:p><w:r><w:t>world</w:t></w:r></w:p></w:body></w:document>`,
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>`})
	xlsx := zipOf(t, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="S" sheetId="1" r:id="r1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="r1" Type="x" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>Hello</t></si></sst>`,
		"xl/worksheets/sheet1.xml":   `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="inlineStr"><is><t>world</t></is></c></row></sheetData></worksheet>`})
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"a.txt", []byte("Hello world")},
		{"a.html", []byte("<html><head><script>evil()</script></head><body><p>Hello</p><p>world</p></body></html>")},
		{"a.rtf", []byte(`{\rtf1\ansi{\fonttbl{\f0 Arial;}}Hello\par world}`)},
		{"a.docx", docx}, {"a.xlsx", xlsx}, {"a.pdf", pdfOf("Hello world")},
	} {
		got := Extract(context.Background(), Kind(c.name, ""), c.data, 1000)
		if got.State != Read || !strings.Contains(got.Text, "Hello") || !strings.Contains(got.Text, "world") || strings.Contains(got.Text, "evil") {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}

func TestBadFilesDoNoHarm(t *testing.T) {
	bomb := zipOf(t, map[string]string{"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + strings.Repeat("A", 300<<20) + `</w:t></w:r></w:p></w:body></w:document>`})
	if len(bomb) > 1<<20 {
		t.Fatal("this is no bomb")
	}
	if got := Extract(context.Background(), "docx", bomb, 1000); len(got.Text) > 1000 || got.State == Read {
		t.Errorf("bomb: %s, %d bytes", got.State, len(got.Text))
	}
	for _, kind := range []string{"docx", "xlsx", "pptx", "odf", "epub", "pdf"} {
		if got := Extract(context.Background(), kind, []byte("%PDF-1.4 PK broken"), 1000); got.State != Failed || got.Text != "" {
			t.Errorf("%s: %+v", kind, got)
		}
	}
	if Kind("photo.jpg", "image/jpeg") != "" {
		t.Error("a picture passes as text")
	}
	if got := Extract(context.Background(), "text", []byte("ä"+strings.Repeat("é", 100)), 11); got.State != Cut || len(got.Text) > 11 {
		t.Errorf("cut: %+v", got)
	}
}
