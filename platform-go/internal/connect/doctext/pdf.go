package doctext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	pdferrors "github.com/klippa-app/go-pdfium/errors"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

const (
	pdfPages  = 5000
	pdfMemory = 512 << 20 // for one file
	pdfAtOnce = 2
)

// box is the sandbox. It is made on first use and thrown away when a file hangs in it.
type box struct {
	pool pdfium.Pool
	stop context.CancelFunc
}

var (
	boxes  sync.Mutex
	shared *box
)

func theBox() (*box, error) {
	boxes.Lock()
	defer boxes.Unlock()
	if shared != nil {
		return shared, nil
	}
	ctx, stop := context.WithCancel(context.Background())
	pool, err := webassembly.Init(webassembly.Config{Context: ctx, MinIdle: 0, MaxIdle: 1, MaxTotal: pdfAtOnce,
		FSConfig: wazero.NewFSConfig(),           // no files at all. Without this line it would see the whole disk
		Stdout:   io.Discard, Stderr: io.Discard, // could hold content
		RuntimeConfig: wazero.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
			WithCloseOnContextDone(true).WithMemoryLimitPages(pdfMemory / 65536)})
	if err != nil {
		stop()
		return nil, err
	}
	shared = &box{pool: pool, stop: stop}
	return shared, nil
}

// drop ends everything that runs in a box. The next file gets a new one.
func (b *box) drop() {
	boxes.Lock()
	if shared == b {
		shared = nil
	}
	boxes.Unlock()
	b.stop()
	go func() {
		defer func() { _ = recover() }()
		_ = b.pool.Close()
	}()
}

func pdf(ctx context.Context, data []byte, out *sink) error {
	if !bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) {
		return errors.New("not a PDF file")
	}
	b, err := theBox()
	if err != nil {
		return fmt.Errorf("%w: %w", errEngine, err)
	}
	inst, err := b.pool.GetInstance(timeCap)
	if err != nil {
		return fmt.Errorf("%w: %w", errEngine, err)
	}
	// The library cannot be told to stop. It works on its own copy of the output, and is ended
	// together with its sandbox when the time is over.
	done := make(chan error, 1)
	part := &sink{left: out.left, keep: out.keep}
	go func() {
		defer func() {
			if recover() != nil {
				done <- errors.New("damaged")
			}
		}()
		err := pdfText(inst, data, part)
		_ = inst.Close()
		done <- err
	}()
	timer := time.NewTimer(timeCap)
	defer timer.Stop()
	select {
	case err = <-done:
	case <-ctx.Done():
		b.drop()
		return ctx.Err()
	case <-timer.C:
		b.drop()
		return context.DeadlineExceeded
	}
	out.pages, out.scans, out.kept, out.rowsTo = part.pages, part.scans, part.kept, part.rowsTo
	if add := out.add(part.b.String()); add != nil {
		return add
	}
	return err
}

func pdfText(inst pdfium.Pdfium, data []byte, out *sink) error {
	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &data})
	if errors.Is(err, pdferrors.ErrPassword) {
		return errLocked
	}
	if err != nil {
		return err
	}
	defer inst.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.Document})
	count, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return err
	}
	spent := time.Duration(0)
	for i := range min(count.PageCount, pdfPages) {
		at := requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: i}}
		page, err := inst.GetPageText(&requests.GetPageText{Page: at})
		if err != nil {
			return err
		}
		if out.pages++; scanned(inst, at, page.Text) {
			out.scans++
			if len(out.kept) < out.keep {
				shot, err := photo(inst, at)
				if err != nil {
					return err
				}
				out.kept = append(out.kept, scan{out.b.Len(), shot})
			}
		}
		if spent < tableTime {
			began := time.Now()
			page.Text = rowsOf(inst, at, page.Text)
			if spent += time.Since(began); spent >= tableTime {
				out.rowsTo = out.pages
			}
		}
		if err := out.add(page.Text); err != nil {
			return err
		}
		if err := out.gap('\n'); err != nil {
			return err
		}
	}
	if count.PageCount > pdfPages {
		return errFull
	}
	return nil
}

const (
	usualDPI  = 200
	mostSide  = 3000 // pixels of the longer side
	smallSide = 60   // services refuse less than 50
)

// photo draws a page the way a person sees it.
func photo(inst pdfium.Pdfium, at requests.Page) ([]byte, error) {
	size, err := inst.GetPageSize(&requests.GetPageSize{Page: at})
	if err != nil {
		return nil, err
	}
	long, short := max(size.Width, size.Height), min(size.Width, size.Height)
	if short <= 0 {
		return nil, errors.New("a page without a size")
	}
	dpi := max(min(usualDPI, int(mostSide*72/long)), 1)
	if short*float64(dpi)/72 < smallSide && long*smallSide/short <= mostSide {
		dpi = int(smallSide*72/short) + 1
	}
	drawn, err := inst.RenderPageInDPI(&requests.RenderPageInDPI{Page: at, DPI: dpi})
	if err != nil {
		return nil, err
	}
	defer drawn.Cleanup()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, drawn.Result.RenderedImage, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// scanned says whether a page is a picture of a page. Scanners and archives often stamp a number or
// a name on it, so a few letters above a picture that fills the page do not make it a text.
func scanned(inst pdfium.Pdfium, at requests.Page, text string) bool {
	switch n := utf8.RuneCountInString(squeeze(text)); {
	case n == 0:
		return picture(inst, at, 0)
	case n <= 30:
		return picture(inst, at, 0.7)
	}
	return false
}

// picture says whether a page shows a picture. A page that is only blank does not count as a scan.
// part is how much of the page it has to cover.
func picture(inst pdfium.Pdfium, at requests.Page, part float64) bool {
	whole := 0.0
	if part > 0 {
		size, err := inst.GetPageSize(&requests.GetPageSize{Page: at})
		if err != nil {
			return false
		}
		whole = size.Width * size.Height
	}
	count, err := inst.FPDFPage_CountObjects(&requests.FPDFPage_CountObjects{Page: at})
	if err != nil {
		return false
	}
	for i := range min(count.Count, 1000) {
		one, err := inst.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: at, Index: i})
		if err != nil {
			return false
		}
		kind, err := inst.FPDFPageObj_GetType(&requests.FPDFPageObj_GetType{PageObject: one.PageObject})
		if err == nil && (kind.Type == enums.FPDF_PAGEOBJ_IMAGE || kind.Type == enums.FPDF_PAGEOBJ_FORM) { // scanners also wrap the picture in a form
			if part == 0 {
				return true
			}
			if b, err := inst.FPDFPageObj_GetBounds(&requests.FPDFPageObj_GetBounds{PageObject: one.PageObject}); err == nil &&
				float64(b.Right-b.Left)*float64(b.Top-b.Bottom) >= part*whole {
				return true
			}
		}
	}
	return false
}
