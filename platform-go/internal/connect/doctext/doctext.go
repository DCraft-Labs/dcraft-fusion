// Package doctext takes the text out of files that other people made. It never trusts them: the
// size of the input, of what is unpacked and of the result are bounded, and PDF files are read
// inside a WebAssembly sandbox with its own memory limit and a time limit.
package doctext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

// What happened to the text of a file.
const (
	Read        = "read"
	Cut         = "cut"           // only the beginning is kept
	Partly      = "partly"        // some pages are pictures, and what is written on them is missing
	NoText      = "no_text_found" // a picture, a scan, or an empty file
	Unsupported = "unsupported"   // a format that cannot be read
	TooLarge    = "too_large"
	Failed      = "failed" // damaged, protected, or it took too long
)

type Result struct {
	Text, State, Note string
	Again             bool // a service did not answer: read the file once more, later
}

const (
	unpackCap = 256 << 20        // bytes unpacked from one file
	timeCap   = 90 * time.Second // for one file
)

type reader func(ctx context.Context, data []byte, out *sink) error

var readers = map[string]reader{
	"text": plain, "html": hyper, "rtf": rich, "docx": word, "xlsx": sheets, "pptx": slides, "odf": open, "epub": book, "pdf": pdf,
}

var byMIME = map[string]string{
	"application/pdf": "pdf", "text/html": "html", "application/xhtml+xml": "html", "application/rtf": "rtf", "text/rtf": "rtf",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   "docx",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template":   "docx",
	"application/vnd.ms-word.document.macroenabled.12":                          "docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         "xlsx",
	"application/vnd.ms-excel.sheet.macroenabled.12":                            "xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": "pptx",
	"application/vnd.openxmlformats-officedocument.presentationml.slideshow":    "pptx",
	"application/vnd.oasis.opendocument.text":                                   "odf",
	"application/vnd.oasis.opendocument.spreadsheet":                            "odf",
	"application/vnd.oasis.opendocument.presentation":                           "odf",
	"application/epub+zip": "epub", "application/json": "text", "application/xml": "text", "application/x-yaml": "text",
	"application/yaml": "text", "application/sql": "text", "application/javascript": "text", "application/x-sh": "text",
}

var byEnding = map[string]string{
	".pdf": "pdf", ".html": "html", ".htm": "html", ".xhtml": "html", ".rtf": "rtf", ".docx": "docx", ".docm": "docx", ".dotx": "docx",
	".xlsx": "xlsx", ".xlsm": "xlsx", ".pptx": "pptx", ".pptm": "pptx", ".ppsx": "pptx", ".odt": "odf", ".ods": "odf", ".odp": "odf",
	".epub": "epub", ".txt": "text", ".md": "text", ".markdown": "text", ".csv": "text", ".tsv": "text", ".json": "text", ".jsonl": "text",
	".xml": "text", ".yaml": "text", ".yml": "text", ".log": "text", ".ini": "text", ".toml": "text", ".sql": "text", ".rst": "text",
	".tex": "text", ".vtt": "text", ".srt": "text", ".ics": "text", ".go": "text", ".py": "text", ".js": "text", ".ts": "text", ".java": "text",
	".c": "text", ".h": "text", ".cpp": "text", ".cs": "text", ".rb": "text", ".rs": "text", ".php": "text", ".sh": "text", ".css": "text",
}

// Kind says how a file would be read, or "" when it cannot be. The caller need not download
// files of an unknown kind.
func Kind(name, mime string) string {
	mime, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	if k := byMIME[mime]; k != "" {
		return k
	}
	if k := byEnding[strings.ToLower(path.Ext(name))]; k != "" {
		return k
	}
	if strings.HasPrefix(mime, "text/") {
		return "text"
	}
	return ""
}

// Unread is the result for a file of an unknown kind.
func Unread(name, mime string) Result {
	if isPicture(name, mime) {
		return Result{State: NoText, Note: "no text found: the file is a picture, and text in pictures is not read"}
	}
	if isRecording(name, mime) {
		return Result{State: Unsupported, Note: "a recording: what is said in it is not read"}
	}
	return Result{State: Unsupported, Note: "this format cannot be read"}
}

// Extract returns at most limit bytes of text.
func Extract(ctx context.Context, kind string, data []byte, limit int) (out Result) {
	h, outer := helpersOf(ctx), ctx
	if mime, ok := strings.CutPrefix(kind, pictureKind); ok && h.Picture != nil {
		return h.picture(ctx, data, mime, limit)
	}
	if ending, ok := strings.CutPrefix(kind, recordingKind); ok && h.Recordings {
		return h.recording(ctx, data, ending, limit)
	}
	read := readers[kind]
	if read == nil {
		return Result{State: Unsupported, Note: "this format cannot be read"}
	}
	defer func() {
		if recover() != nil { // the content of a file must never stop the source
			out = Result{State: Failed, Note: "the file is damaged"}
		}
	}()
	ctx, stop := context.WithTimeout(ctx, timeCap)
	defer stop()
	to := &sink{left: limit}
	if h.Picture != nil {
		to.keep = h.Pages
	}
	err := read(ctx, data, to)
	if err == nil && ctx.Err() == nil && len(to.kept) > 0 {
		return h.pages(outer, to, limit)
	}
	text := tidy(to.b.String())
	switch {
	case errors.Is(err, errFull):
		return Result{Text: text, State: Cut, Note: fmt.Sprintf("only the first %d kB of text are kept", limit>>10)}
	case errors.Is(err, errUnpacked):
		return Result{State: TooLarge, Note: "the file unpacks to more than is allowed"}
	case ctx.Err() != nil:
		return Result{State: Failed, Note: "reading the file took too long"}
	case errors.Is(err, errEngine):
		slog.Error("the reader for PDF files does not work", "err", err)
		return Result{State: Failed, Note: "the reader for this format did not start. This is no fault of the file"}
	case errors.Is(err, errLocked):
		return Result{State: Failed, Note: "the file is protected with a password"}
	case err != nil:
		return Result{State: Failed, Note: "the file is damaged or not what its name says"}
	case text == "" && to.scans > 0:
		return Result{State: NoText, Note: "no text found: the pages are pictures, for example a scan, and text in pictures is not read"}
	case text == "":
		return Result{State: NoText, Note: "no text found: the file is empty or holds only pictures"}
	case to.scans > 0:
		return Result{Text: text, State: Partly, Note: fmt.Sprintf("no text, or only a few letters, found on %d of %d pages: they are pictures, for example a scan", to.scans, to.pages)}
	}
	return Result{Text: text, State: Read, Note: to.remark()}
}

var (
	errFull     = errors.New("enough text")
	errUnpacked = errors.New("unpacks to too much")
	errLocked   = errors.New("protected")
	errEngine   = errors.New("the engine does not start")
)

// sink collects text up to a limit.
type sink struct {
	b    strings.Builder
	left int
	last byte
	// For PDF files: how many pages there are, and how many of them hold a picture and no text.
	pages, scans int
	rowsTo       int  // after so many pages the tables were no longer looked for
	unseen       bool // text that a reader does not see was left out
	keep         int  // so many of those pages are kept as pictures for a service
	kept         []scan
}

// remark is what a person should know about a text that was read.
func (s *sink) remark() string {
	var says []string
	if s.unseen {
		says = append(says, "text that the file hides from its readers was left out")
	}
	if s.rowsTo > 0 && s.rowsTo < s.pages {
		says = append(says, fmt.Sprintf("the file is long: after page %d the tables are not kept in rows", s.rowsTo))
	}
	return strings.Join(says, "; ")
}

func (s *sink) add(text string) error {
	if text == "" {
		return nil
	}
	if len(text) > s.left {
		n := s.left
		for n > 0 && !utf8.RuneStart(text[n]) { // never half a character
			n--
		}
		text = text[:n]
		s.b.WriteString(text)
		s.left = 0
		return errFull
	}
	s.b.WriteString(text)
	s.left -= len(text)
	s.last = text[len(text)-1]
	return nil
}

// gap writes a separator unless the text already ends with one.
func (s *sink) gap(c byte) error {
	if s.last == 0 || s.last == '\n' || s.last == c {
		return nil
	}
	return s.add(string(c))
}

func plain(_ context.Context, data []byte, out *sink) error {
	if len(data) > 0 && bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 && !utf16Text(data) {
		return errors.New("not text")
	}
	return out.add(decode(data))
}

func utf16Text(b []byte) bool {
	return len(b) >= 2 && (b[0] == 0xFF && b[1] == 0xFE || b[0] == 0xFE && b[1] == 0xFF)
}

// decode handles UTF-8, UTF-16 with its mark, and otherwise the old Western character set.
func decode(b []byte) string {
	if utf16Text(b) {
		big, units := b[0] == 0xFE, make([]uint16, 0, len(b)/2)
		for i := 2; i+1 < len(b); i += 2 {
			if big {
				units = append(units, uint16(b[i])<<8|uint16(b[i+1]))
			} else {
				units = append(units, uint16(b[i+1])<<8|uint16(b[i]))
			}
		}
		return string(utf16.Decode(units))
	}
	b = bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF"))
	if utf8.Valid(b) {
		return string(b)
	}
	text, err := charmap.Windows1252.NewDecoder().Bytes(b)
	if err != nil {
		return string(b)
	}
	return string(text)
}
