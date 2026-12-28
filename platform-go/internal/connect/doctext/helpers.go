package doctext

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// ServiceFailed is the state of a file whose pictures or sound wait for a service that did not answer.
const ServiceFailed = "service_failed"

// ErrRefused means that a service cannot read this one picture or recording, or not all of it.
// Asking again does not help. A text that comes with it is kept. Every other error means that the service itself does not work now.
var ErrRefused = errors.New("the service cannot read it")

// Helpers are services that a person named, for what this package cannot read by itself.
type Helpers struct {
	Mark string // changes with the services, so that files are read once more
	// Picture returns the text in a picture, "" when there is none. nil: pictures are not read.
	Picture    func(ctx context.Context, data []byte, mime string) (string, error)
	PictureBy  string // the name of the service, for the remark
	Pages      int    // most pictures of one file
	Recordings bool   // read the length of audio and video
	// Listen writes down what is said. nil: only the length is read.
	Listen     func(ctx context.Context, name string, data []byte) (Transcript, error)
	ListenBy   string
	ListenMost int // bytes that the service takes at once
}

// Transcript is what somebody said, with the times when the service gives them.
type Transcript struct {
	Seconds float64
	Text    string // when there are no lines
	Lines   []Line
}

type Line struct {
	From float64 // seconds from the beginning
	Text string
}

type helpersKey struct{}

// With makes Extract use the services. nil changes nothing.
func With(ctx context.Context, h *Helpers) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, helpersKey{}, h)
}

// MarkOf returns the Mark of the services in use, or "".
func MarkOf(ctx context.Context) string { return helpersOf(ctx).Mark }

func helpersOf(ctx context.Context) *Helpers {
	if h, ok := ctx.Value(helpersKey{}).(*Helpers); ok {
		return h
	}
	return &Helpers{}
}

const (
	helperTime  = 5 * time.Minute // for all pictures or the sound of one file. Changed rights wait for it
	pagesAtOnce = 4
)

var pictureMIME = map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".tif": "image/tiff", ".tiff": "image/tiff",
	".gif": "image/gif", ".bmp": "image/bmp", ".webp": "image/webp", ".heic": "image/heic"}

var recordings = map[string]bool{".mp3": true, ".mp4": true, ".m4a": true, ".m4v": true, ".mov": true, ".wav": true, ".ogg": true, ".oga": true,
	".opus": true, ".flac": true, ".webm": true, ".mkv": true, ".mka": true, ".mpga": true, ".mpeg": true, ".aac": true, ".avi": true, ".wma": true, ".wmv": true}

func bare(mime string) string {
	mime, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	return mime
}

func isPicture(name, mime string) bool {
	return strings.HasPrefix(bare(mime), "image/") || pictureMIME[strings.ToLower(path.Ext(name))] != ""
}

func isRecording(name, mime string) bool {
	m := bare(mime)
	return strings.HasPrefix(m, "audio/") || strings.HasPrefix(m, "video/") || recordings[strings.ToLower(path.Ext(name))]
}

const (
	pictureKind   = "picture:"
	recordingKind = "recording:"
)

// KindFor is Kind, plus what the services of this source can read.
func KindFor(ctx context.Context, name, mime string) string {
	if k := Kind(name, mime); k != "" {
		return k
	}
	h := helpersOf(ctx)
	switch {
	case h.Picture != nil && isPicture(name, mime):
		if m := pictureMIME[strings.ToLower(path.Ext(name))]; m != "" {
			return pictureKind + m
		}
		return pictureKind + bare(mime)
	case h.Recordings && isRecording(name, mime):
		if ext := strings.ToLower(path.Ext(name)); recordings[ext] {
			return recordingKind + ext
		}
		return recordingKind + "." + strings.TrimPrefix(path.Base(bare(mime)), "x-")
	}
	return ""
}

// away is the result when a service did not answer. Its errors hold no contents.
func away(text, what, by string, err error) Result {
	slog.Error("a service that reads files does not work", "service", by, "err", err)
	return Result{Text: text, State: ServiceFailed, Again: true, Note: clip(fmt.Sprintf("%s: %s did not answer (%s). It is tried again", what, by, err))}
}

func clip(s string) string {
	if r := []rune(s); len(r) > 500 {
		return string(r[:500])
	}
	return s
}

func (h *Helpers) picture(ctx context.Context, data []byte, mime string, limit int) Result {
	ctx, stop := context.WithTimeout(ctx, helperTime)
	defer stop()
	text, err := h.Picture(ctx, data, mime)
	switch {
	case errors.Is(err, ErrRefused) && tidy(text) == "":
		return Result{State: NoText, Note: clip(fmt.Sprintf("no text found: the file is a picture, and %s could not read it (%s)", h.PictureBy, err))}
	case errors.Is(err, ErrRefused):
		return shorten(tidy(text), limit, Result{State: Partly, Note: clip(fmt.Sprintf("read from a picture by %s, but not all of it (%s)", h.PictureBy, err))})
	case err != nil:
		return away("", "the text in this picture is missing", h.PictureBy, err)
	}
	if text = tidy(text); text == "" {
		return Result{State: NoText, Note: "no text found in this picture, also not by " + h.PictureBy}
	}
	return shorten(text, limit, Result{State: Read, Note: "read from a picture by " + h.PictureBy + ", which can make mistakes"})
}

// scan is a page that is a picture, and its place in the text.
type scan struct {
	at   int
	data []byte
}

// pages puts the text of scanned pages where it belongs.
func (h *Helpers) pages(ctx context.Context, s *sink, limit int) Result {
	ctx, stop := context.WithTimeout(ctx, helperTime)
	defer stop()
	texts, refused := make([]string, len(s.kept)), make([]error, len(s.kept))
	work, inner := errgroup.WithContext(ctx)
	work.SetLimit(pagesAtOnce)
	for i, p := range s.kept {
		work.Go(func() error {
			var err error
			if texts[i], err = h.Picture(inner, p.data, "image/jpeg"); errors.Is(err, ErrRefused) {
				refused[i], err = err, nil
			}
			return err
		})
	}
	whole := s.b.String()
	if err := work.Wait(); err != nil {
		return away(tidy(whole), fmt.Sprintf("the text of %d of %d pages is missing, because they are pictures", s.scans, s.pages), h.PictureBy, err)
	}
	var b strings.Builder
	from, read, why := 0, 0, error(nil)
	for i, p := range s.kept {
		b.WriteString(whole[from:p.at])
		if from = p.at; strings.TrimSpace(texts[i]) != "" {
			b.WriteString(strings.TrimSpace(texts[i]) + "\n")
			if refused[i] == nil {
				read++
			}
		}
		if refused[i] != nil {
			why = refused[i]
		}
	}
	b.WriteString(whole[from:])
	var note []string
	if read > 0 {
		note = append(note, fmt.Sprintf("%d of %d pages were read from pictures by %s, which can make mistakes", read, s.pages, h.PictureBy))
	}
	if left := s.scans - read; left > 0 {
		text := fmt.Sprintf("no text, or only a few letters, found on %d of %d pages", left, s.pages)
		if s.scans > len(s.kept) {
			text += fmt.Sprintf(". Only %d scanned pages per file are read", h.Pages)
		}
		if why != nil {
			text += fmt.Sprintf(". %s could not read all of them (%s)", h.PictureBy, why)
		}
		note = append(note, text)
	}
	out := Result{State: Read, Note: clip(strings.Join(note, "; "))}
	text := tidy(b.String())
	switch {
	case text == "":
		out.State = NoText
	case s.scans > read:
		out.State = Partly
	}
	return shorten(text, limit, out)
}

func (h *Helpers) recording(ctx context.Context, data []byte, ending string, limit int) Result {
	seconds := lengthOf(data)
	about := func(seconds float64) string {
		length := "length not known"
		if seconds > 0 {
			length = clock(seconds) + " long"
		}
		return fmt.Sprintf("a recording, %s, %s, %.1f MB", length, strings.ToUpper(strings.TrimPrefix(ending, ".")), float64(len(data))/1e6)
	}
	switch {
	case h.Listen == nil:
		return Result{State: NoText, Note: about(seconds) + ". What is said in it is not read"}
	case h.ListenMost > 0 && len(data) > h.ListenMost:
		return Result{State: TooLarge, Note: fmt.Sprintf("%s. %s takes at most %d MB", about(seconds), h.ListenBy, h.ListenMost>>20)}
	}
	ctx, stop := context.WithTimeout(ctx, helperTime)
	defer stop()
	said, err := h.Listen(ctx, "recording"+ending, data)
	if seconds <= 0 {
		seconds = said.Seconds
	}
	switch {
	case errors.Is(err, ErrRefused):
		return Result{State: Failed, Note: clip(fmt.Sprintf("%s. %s could not read it (%s)", about(seconds), h.ListenBy, err))}
	case err != nil:
		return away("", about(seconds)+". Its transcript is missing", h.ListenBy, err)
	}
	text, marks := said.write()
	if text == "" {
		return Result{State: NoText, Note: about(seconds) + ". " + h.ListenBy + " heard nobody speak"}
	}
	note := about(seconds) + ", written down by " + h.ListenBy + ", which can make mistakes"
	if !marks {
		note += ". The service gave no times"
	}
	return shorten(text, limit, Result{State: Read, Note: note})
}

const lineLength = 30 // seconds: short remarks share one time mark

// write puts the time before every line, such as [0:01:05].
func (t Transcript) write() (text string, marks bool) {
	if len(t.Lines) == 0 {
		return tidy(t.Text), false
	}
	var b strings.Builder
	begun := -1.0
	for _, l := range t.Lines {
		said := strings.Join(strings.Fields(l.Text), " ")
		if said == "" {
			continue
		}
		if begun < 0 || l.From-begun >= lineLength {
			if begun >= 0 {
				b.WriteByte('\n')
			}
			begun = l.From
			b.WriteString("[" + clock(l.From) + "]")
		}
		b.WriteString(" " + said)
	}
	return tidy(b.String()), true
}

func clock(seconds float64) string {
	n := int(seconds + 0.5)
	return fmt.Sprintf("%d:%02d:%02d", n/3600, n/60%60, n%60)
}

func tidy(text string) string {
	return strings.TrimSpace(strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), "\uFFFD"))
}

// shorten applies the limit of the source to a text that a service made.
func shorten(text string, limit int, out Result) Result {
	s := &sink{left: limit}
	if s.add(text) != nil {
		out.State, out.Note = Cut, fmt.Sprintf("only the first %d kB of text are kept; %s", limit>>10, out.Note)
	}
	out.Text = s.b.String()
	return out
}
