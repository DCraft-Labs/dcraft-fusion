package doctext

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image/jpeg"
	"math"
	"strings"
	"sync"
	"testing"
)

func TestScansWithAService(t *testing.T) {
	var mu sync.Mutex
	seen, fail := 0, error(nil)
	h := &Helpers{Mark: "m", PictureBy: "the service", Pages: 2, Picture: func(_ context.Context, data []byte, mime string) (string, error) {
		size, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil || mime != "image/jpeg" || size.Width != 1700 || size.Height != 2200 {
			t.Errorf("the picture of the page: %v %+v", err, size)
		}
		mu.Lock()
		defer mu.Unlock()
		seen++
		return "Scanned", fail
	}}
	ctx := With(context.Background(), h)
	for _, c := range []struct {
		pages             []string
		fail              error
		state, text, note string
	}{
		{[]string{"text", "blank"}, nil, Read, "Hello", ""},
		{[]string{"text", "scan", "text"}, nil, Read, "Hello\nScanned\nHello", "1 of 3 pages were read from pictures by the service"},
		{[]string{"scan", "scan", "scan"}, nil, Partly, "Scanned\nScanned", "Only 2 scanned pages per file are read"},
		{[]string{"scan", "text"}, fmt.Errorf("%w: odd", ErrRefused), Partly, "Scanned\nHello", "could not read all of them (the service cannot read it: odd)"},
		{[]string{"text", "scan"}, errors.New("down"), ServiceFailed, "Hello", "did not answer (down). It is tried again"},
	} {
		fail = c.fail
		got := Extract(ctx, "pdf", pdfPagesOf(c.pages...), 1000)
		if got.State != c.state || got.Text != c.text || !strings.Contains(got.Note, c.note) || got.Again != (c.state == ServiceFailed) {
			t.Errorf("%v: %+v", c.pages, got)
		}
	}
	before := seen
	if got := Extract(context.Background(), "pdf", pdfPagesOf("scan"), 1000); got.State != NoText || seen != before {
		t.Errorf("without a service: %+v", got)
	}
	if got := Extract(ctx, "pdf", pdfPagesOf("scan"), 4); got.State != ServiceFailed { // fail is still set
		t.Errorf("%+v", got)
	}
	fail = nil
	if got := Extract(ctx, "pdf", pdfPagesOf("scan"), 4); got.State != Cut || got.Text != "Scan" {
		t.Errorf("the limit of the source: %+v", got)
	}
}

// A page with a stamp on the picture of a page counts as a scan.
func TestStampedScan(t *testing.T) {
	data := pdfPagesOf("scan")
	old, stamped := "q 600 0 0 700 0 0 cm /I Do Q", "q 600 0 0 700 0 0 cm /I Do Q BT /F1 24 Tf 72 740 Td (Page 1) Tj ET"
	s := strings.Replace(string(data), old, stamped, 1)
	s = strings.Replace(s, fmt.Sprintf("/Length %d>>\nstream\nq", len(old)), fmt.Sprintf("/Length %d>>\nstream\nq", len(stamped)), 1)
	if got := Extract(context.Background(), "pdf", []byte(s), 1000); got.State != Partly || got.Text != "Page 1" {
		t.Errorf("%+v", got)
	}
}

func TestLengths(t *testing.T) {
	be, le := binary.BigEndian, binary.LittleEndian
	box := func(name string, body []byte) []byte {
		return append(append(be.AppendUint32(nil, uint32(8+len(body))), name...), body...)
	}
	mvhd := be.AppendUint32(be.AppendUint32(make([]byte, 12), 1000), 200_000)
	mp4 := append(append(box("ftyp", []byte("isom0000")), box("mdat", make([]byte, 50))...), box("moov", append(box("free", nil), box("mvhd", mvhd)...))...)
	flac := append([]byte("fLaC\x00\x00\x00\x22"), make([]byte, 34)...)
	rate, samples := uint32(44100), uint64(44100*90)
	flac[18], flac[19], flac[20] = byte(rate>>12), byte(rate>>4), byte(rate<<4)
	flac[21] = byte(samples >> 32)
	be.PutUint32(flac[22:], uint32(samples))
	page := func(at uint64, body string) []byte {
		return append(append(le.AppendUint64([]byte("OggS\x00\x00"), at), make([]byte, 13)...), body...)
	}
	opus := append(page(0, "OpusHead\x01\x02\x38\x01\x80\xbb\x00\x00"), page(48000*61+312, "")...)
	mp3 := append([]byte("ID3\x04\x00\x00\x00\x00\x00\x05"), 1, 2, 3, 4, 5)
	for range 1000 { // MPEG 1 layer III, 128 kbit/s, 44100 Hz: 417 bytes and 1152 samples
		mp3 = append(append(mp3, 0xFF, 0xFB, 0x90, 0x00), make([]byte, 413)...)
	}
	mp3 = append(mp3, "TAG and a title"...)
	webm := append([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x80, 0x15, 0x49, 0xA9, 0x66, 0x90, 0x2A, 0xD7, 0xB1, 0x83, 0x0F, 0x42, 0x40, 0x44, 0x89, 0x88}, be.AppendUint64(nil, math.Float64bits(12_500))...)
	for name, c := range map[string]struct {
		data []byte
		want float64
	}{"mp4": {mp4, 200}, "flac": {flac, 90}, "opus": {opus, 61}, "mp3": {mp3, 1000 * 1152.0 / 44100}, "webm": {webm, 12.5}, "none": {[]byte(strings.Repeat("no recording ", 9)), 0}} {
		if got := lengthOf(c.data); math.Abs(got-c.want) > 0.01 {
			t.Errorf("%s: %f, wanted %f", name, got, c.want)
		}
		for i := 0; i < len(c.data) && i < 200; i++ { // broken files do no harm
			lengthOf(c.data[:i])
			odd := bytes.Clone(c.data)
			odd[i] ^= 0xFF
			lengthOf(odd)
		}
	}
}
