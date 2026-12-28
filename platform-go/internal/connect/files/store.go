package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// object is one file in a bucket. Version changes whenever its content is written again.
type object struct {
	Name     string
	Version  string
	Size     int64
	Modified time.Time
}

// store is a bucket or container.
type store interface {
	// list calls each for every file whose name starts with prefix, in the order of the names.
	list(ctx context.Context, prefix string, each func(object) error) error
	// open reads length bytes from an offset. It returns errChanged when the file no longer has
	// this version, or is gone, and a refusal when trying again is of no use.
	open(ctx context.Context, o object, from, length int64) (io.ReadCloser, error)
	// explain says in plain words what the storage refused.
	explain(doing string, err error) error
	Close() error
}

// refusal is an answer of the storage that another try would not change.
type refusal struct{ error }

func (r refusal) Unwrap() error { return r.error }

var errChanged = errors.New("the file changed while it was read")

const readTries = 5

// steady reads a file from start to end. When the connection breaks, for example because the
// destination was slow, it goes on at the same place of the same version.
type steady struct {
	ctx   context.Context
	st    store
	o     object
	at    int64
	body  io.ReadCloser
	fails int
}

func (s *steady) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if s.at >= s.o.Size {
			return 0, io.EOF
		}
		var err error
		if s.body == nil {
			s.body, err = s.st.open(s.ctx, s.o, s.at, s.o.Size-s.at)
		}
		if err == nil {
			var n int
			n, err = s.body.Read(p)
			s.at += int64(n)
			if n > 0 {
				s.fails = 0
				return n, nil // an error comes again with the next call
			}
			if err == nil {
				continue
			}
		}
		_ = s.Close()
		if refused := (refusal{}); errors.Is(err, errChanged) || s.ctx.Err() != nil || errors.As(err, &refused) {
			return 0, err
		}
		if s.fails++; s.fails >= readTries {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, s.st.explain("read "+s.o.Name, err)
		}
		select {
		case <-s.ctx.Done():
			return 0, s.ctx.Err()
		case <-time.After(time.Duration(s.fails) * time.Second):
		}
	}
}

func (s *steady) Close() error {
	if s.body == nil {
		return nil
	}
	err := s.body.Close()
	s.body = nil
	return err
}

// random reads any part of a file, as Parquet needs it.
type random struct {
	ctx context.Context
	st  store
	o   object
	at  int64
}

func (r *random) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= r.o.Size {
		return 0, io.EOF
	}
	want := min(int64(len(p)), r.o.Size-off)
	s := &steady{ctx: r.ctx, st: r.st, o: r.o, at: off}
	defer s.Close()
	s.o.Size = off + want // asks only for this part
	n, err := io.ReadFull(s, p[:want])
	if err == nil && want < int64(len(p)) {
		err = io.EOF
	}
	return n, err
}

func (r *random) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.at
	case io.SeekEnd:
		offset += r.o.Size
	}
	if offset < 0 {
		return 0, fmt.Errorf("a position before the start of the file")
	}
	r.at = offset
	return offset, nil
}
