package mainframe

import (
	bigendian "encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Ways in which records follow each other in a file.
const (
	Fixed    = "fixed length"
	Variable = "variable length (RDW)"
	Blocks   = "variable length in blocks (BDW and RDW)"
)

// Wrong is an error that reading the file again does not change.
type Wrong struct{ error }

func wrong(format string, args ...any) error { return Wrong{fmt.Errorf(format, args...)} }

// Records cuts a file into records.
type Records struct {
	in     io.Reader
	how    string
	buf    []byte
	number int64
	left   int // bytes of the block
}

// Records reads a file. length is the length of a fixed record when it is longer than the copybook says, or 0.
func (l *Layout) Records(in io.Reader, how string, length int) (*Records, error) {
	r := &Records{in: in, how: how}
	switch how {
	case Fixed, "":
		if length == 0 {
			length = l.size
		}
		if length < l.size {
			return nil, wrong("the copybook describes records of %d bytes, but the settings say %d", l.size, length)
		}
		if length > mostRecord {
			return nil, wrong("a record may have at most %d bytes", mostRecord)
		}
		r.how, r.buf = Fixed, make([]byte, length)
	case Variable, Blocks:
		r.buf = make([]byte, 32<<10)
	default:
		return nil, wrong("the kind of records %q is not known", clip(how))
	}
	return r, nil
}

// Next returns the bytes of the next record. They change with the call after it.
func (r *Records) Next() ([]byte, error) {
	if r.how == Fixed {
		n, err := io.ReadFull(r.in, r.buf)
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, wrong("the file ends inside record %d: %d bytes are left, and a record has %d. Either the copybook does not describe this file, or the file was changed on its way, for example sent as text", r.number+1, n, len(r.buf))
		}
		if err == nil {
			r.number++
		}
		return r.buf, err
	}
	if r.how == Blocks && r.left == 0 {
		n, err := r.word()
		if err != nil {
			return nil, err
		}
		size := int(n >> 16)
		if n>>31 == 1 { // a large block has 31 bits for its length
			size = int(n & 0x7fffffff)
		}
		if size < 8 {
			return nil, r.notSo("block")
		}
		r.left = size - 4
	}
	n, err := r.word()
	if err != nil {
		return nil, err
	}
	size := int(n >> 16)
	if size < 4 || size > 32<<10 || r.how == Blocks && size > r.left {
		return nil, r.notSo("record")
	}
	if n&0xff00 != 0 {
		return nil, wrong("record %d is one of several pieces (a spanned record, RECFM=VBS). Copy the file to one without them first", r.number+1)
	}
	r.left = max(r.left-size, 0)
	rec := r.buf[:size-4]
	if _, err := io.ReadFull(r.in, rec); err != nil {
		if err == io.EOF || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, wrong("the file ends inside record %d", r.number+1)
		}
		return nil, err
	}
	r.number++
	return rec, nil
}

func (r *Records) notSo(what string) error {
	return wrong("the length of the %s after record %d makes no sense. Either the file has records of another kind, or its lengths were removed when it was copied (keep them with the option RDW of the transfer)", what, r.number)
}

func (r *Records) word() (uint32, error) {
	var b [4]byte
	_, err := io.ReadFull(r.in, b[:])
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, wrong("the file ends inside the length of record %d", r.number+1)
	}
	return bigendian.BigEndian.Uint32(b[:]), err
}
