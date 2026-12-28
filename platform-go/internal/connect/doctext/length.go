package doctext

import (
	"bytes"
	"encoding/binary"
	"math"
)

// lengthOf returns how many seconds a recording takes, or 0 when that cannot be told. It reads only
// what the file says about itself. Every place is checked, because the file can say anything.
func lengthOf(b []byte) (seconds float64) {
	defer func() {
		if recover() != nil || math.IsNaN(seconds) || seconds < 0 || seconds > 1e7 {
			seconds = 0
		}
	}()
	switch {
	case len(b) < 16:
	case string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE":
		return wavLength(b)
	case string(b[:4]) == "fLaC":
		rate := uint32(b[18])<<12 | uint32(b[19])<<4 | uint32(b[20])>>4
		samples := uint64(b[21]&15)<<32 | uint64(binary.BigEndian.Uint32(b[22:]))
		return float64(samples) / float64(rate)
	case string(b[:4]) == "OggS":
		return oggLength(b)
	case string(b[4:8]) == "ftyp":
		return mp4Length(b)
	case bytes.HasPrefix(b, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return matroskaLength(b)
	case string(b[:3]) == "ID3" || b[0] == 0xFF && b[1]&0xE0 == 0xE0:
		return mp3Length(b)
	}
	return 0
}

func wavLength(b []byte) float64 {
	perSecond := 0.0
	for at := 12; at+8 <= len(b); {
		size := int(binary.LittleEndian.Uint32(b[at+4:]))
		switch string(b[at : at+4]) {
		case "fmt ":
			perSecond = float64(binary.LittleEndian.Uint32(b[at+16:]))
		case "data":
			return float64(min(size, len(b)-at-8)) / perSecond // a stream may not know its size
		}
		at += 8 + size + size&1
	}
	return 0
}

func oggLength(b []byte) float64 {
	rate, skip := 0.0, 0.0
	head := b[:min(len(b), 4096)]
	if i := bytes.Index(head, []byte("OpusHead")); i >= 0 {
		rate, skip = 48000, float64(binary.LittleEndian.Uint16(b[i+10:]))
	} else if i := bytes.Index(head, []byte("\x01vorbis")); i >= 0 {
		rate = float64(binary.LittleEndian.Uint32(b[i+12:]))
	} else {
		return 0
	}
	last := bytes.LastIndex(b, []byte("OggS"))
	return (float64(binary.LittleEndian.Uint64(b[last+6:])) - skip) / rate
}

// mp4Length looks for moov/mvhd. ISO/IEC 14496-12.
func mp4Length(b []byte) float64 {
	for depth := 0; depth < 2; depth++ {
		inner := []byte(nil)
		for at := 0; at+8 <= len(b); {
			size, head := uint64(binary.BigEndian.Uint32(b[at:])), 8
			if size == 1 {
				size, head = binary.BigEndian.Uint64(b[at+8:]), 16
			}
			if size == 0 {
				size = uint64(len(b) - at)
			}
			if size < uint64(head) || size > uint64(len(b)-at) {
				return 0
			}
			body := b[at+head : at+int(size)]
			switch name := string(b[at+4 : at+8]); {
			case depth == 0 && name == "moov":
				inner = body
			case depth == 1 && name == "mvhd" && body[0] == 1:
				return float64(binary.BigEndian.Uint64(body[24:])) / float64(binary.BigEndian.Uint32(body[20:]))
			case depth == 1 && name == "mvhd":
				return float64(binary.BigEndian.Uint32(body[16:])) / float64(binary.BigEndian.Uint32(body[12:]))
			}
			at += int(size)
		}
		b = inner
	}
	return 0
}

// matroskaLength reads the length from the head of a WebM or Matroska file. RFC 9559.
func matroskaLength(b []byte) float64 {
	head := b[:min(len(b), 1<<20)]
	info := bytes.Index(head, []byte{0x15, 0x49, 0xA9, 0x66})
	if info < 0 {
		return 0
	}
	head = head[info : info+min(len(head)-info, 4096)]
	scale := 1e6 // nanoseconds
	if i := bytes.Index(head, []byte{0x2A, 0xD7, 0xB1}); i >= 0 {
		n := int(head[i+3] & 0x7F)
		if n < 1 || n > 8 {
			return 0
		}
		scale = 0
		for _, c := range head[i+4 : i+4+n] {
			scale = scale*256 + float64(c)
		}
	}
	i := bytes.Index(head, []byte{0x44, 0x89})
	if i < 0 {
		return 0 // recorded live: the file does not say it
	}
	switch head[i+2] {
	case 0x84:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(head[i+3:]))) * scale / 1e9
	case 0x88:
		return math.Float64frombits(binary.BigEndian.Uint64(head[i+3:])) * scale / 1e9
	}
	return 0
}

var (
	mp3Rates = [2][16]int{{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}, // MPEG 1, layer III, in kbit/s
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}} // MPEG 2 and 2.5
	mp3Samples = [3]int{44100, 48000, 32000}
)

// mp3Length adds up the frames, because the rate may change from one to the next.
func mp3Length(b []byte) float64 {
	at := 0
	if string(b[:3]) == "ID3" {
		at = 10 + (int(b[6])<<21 | int(b[7])<<14 | int(b[8])<<7 | int(b[9]))
	}
	seconds, frames := 0.0, 0
	for at+4 <= len(b) {
		h := binary.BigEndian.Uint32(b[at:])
		version, layer := h>>19&3, h>>17&3 // 3 is MPEG 1, 2 is MPEG 2, 0 is MPEG 2.5; layer 1 is III
		if h>>21 != 0x7FF || version == 1 || layer != 1 || h>>10&3 == 3 {
			if frames > 0 || at > 1<<20 {
				break // the tags at the end, or no MP3
			}
			at++
			continue
		}
		low, samples, hz := 0, 1152, mp3Samples[h>>10&3]
		if version != 3 {
			low, samples, hz = 1, 576, hz/2
			if version == 0 {
				hz /= 2
			}
		}
		rate := mp3Rates[low][h>>12&15] * 1000
		if rate == 0 {
			break
		}
		at += samples/8*rate/hz + int(h>>9&1)
		seconds += float64(samples) / float64(hz)
		frames++
	}
	if frames < 3 {
		return 0
	}
	return seconds
}
