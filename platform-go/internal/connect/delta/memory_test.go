package delta

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"

	"dcraft/platform/internal/connect"
)

// ram is a storage that can fail at any call, before or after it did its work.
type ram struct {
	mu       sync.Mutex
	objects  map[string]*driver.ListObject
	bodies   map[string][]byte
	calls    int
	failAt   int  // the number of the call that fails, 0 for none
	after    bool // it fails after its work, as when only the answer is lost
	careless bool // ignores conditions
}

var errBroken, errExists, errAbsent = errors.New("broken"), errors.New("exists"), errors.New("absent")

func newRAM() *ram {
	return &ram{objects: map[string]*driver.ListObject{}, bodies: map[string][]byte{}}
}

func (m *ram) open() (*blob.Bucket, error) { return blob.NewBucket(disk{m}), nil }

func (m *ram) destination() *destination {
	d, err := start(m.open, "memory", 7, 0)
	if err != nil {
		panic(err)
	}
	d.probed = !m.careless
	return d
}

func (m *ram) do(work func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.calls == m.failAt && !m.after {
		return errBroken
	}
	err := work()
	if m.calls == m.failAt {
		return errBroken
	}
	return err
}

func (m *ram) names(part string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.bodies {
		if strings.Contains(k, part) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

type disk struct{ *ram }

func (b disk) ErrorCode(err error) gcerrors.ErrorCode {
	switch {
	case errors.Is(err, errAbsent):
		return gcerrors.NotFound
	case errors.Is(err, errExists):
		return gcerrors.FailedPrecondition
	}
	return gcerrors.Unknown
}
func (b disk) As(any) bool             { return false }
func (b disk) ErrorAs(error, any) bool { return false }
func (b disk) Close() error            { return nil }
func (b disk) Copy(context.Context, string, string, *driver.CopyOptions) error {
	return errors.New("no")
}
func (b disk) SignedURL(context.Context, string, *driver.SignedURLOptions) (string, error) {
	return "", errors.New("no")
}

func (b disk) Attributes(_ context.Context, key string) (out *driver.Attributes, err error) {
	err = b.do(func() error {
		o := b.objects[key]
		if o == nil {
			return errAbsent
		}
		out = &driver.Attributes{ModTime: o.ModTime, Size: o.Size}
		return nil
	})
	return out, err
}

func (b disk) ListPaged(_ context.Context, opts *driver.ListOptions) (*driver.ListPage, error) {
	page := &driver.ListPage{}
	err := b.do(func() error {
		seen := map[string]bool{}
		for k, o := range b.objects {
			if !strings.HasPrefix(k, opts.Prefix) {
				continue
			}
			if at := strings.Index(k[len(opts.Prefix):], opts.Delimiter); opts.Delimiter != "" && at >= 0 {
				if dir := k[:len(opts.Prefix)+at+1]; !seen[dir] {
					seen[dir] = true
					page.Objects = append(page.Objects, &driver.ListObject{Key: dir, IsDir: true})
				}
				continue
			}
			page.Objects = append(page.Objects, o)
		}
		slices.SortFunc(page.Objects, func(x, y *driver.ListObject) int { return strings.Compare(x.Key, y.Key) })
		return nil
	})
	return page, err
}

type reader struct {
	io.Reader
	at driver.ReaderAttributes
}

func (r reader) Close() error                         { return nil }
func (r reader) As(any) bool                          { return false }
func (r reader) Attributes() *driver.ReaderAttributes { return &r.at }

func (b disk) NewRangeReader(_ context.Context, key string, at, n int64, _ *driver.ReaderOptions) (out driver.Reader, err error) {
	err = b.do(func() error {
		raw, ok := b.bodies[key]
		if !ok {
			return errAbsent
		}
		part := raw[min(at, int64(len(raw))):]
		if n >= 0 {
			part = part[:min(n, int64(len(part)))]
		}
		out = reader{bytes.NewReader(part), driver.ReaderAttributes{Size: int64(len(raw)), ModTime: b.objects[key].ModTime}}
		return nil
	})
	return out, err
}

type writer struct {
	bytes.Buffer
	b    disk
	ctx  context.Context
	key  string
	once bool
}

func (b disk) NewTypedWriter(ctx context.Context, key, _ string, opts *driver.WriterOptions) (driver.Writer, error) {
	return &writer{b: b, ctx: ctx, key: key, once: opts.IfNotExist && !b.careless}, nil
}

func (w *writer) Close() error {
	if w.ctx.Err() != nil {
		return w.ctx.Err()
	}
	return w.b.do(func() error {
		if w.once && w.b.bodies[w.key] != nil {
			return errExists
		}
		w.b.bodies[w.key] = bytes.Clone(w.Bytes())
		w.b.objects[w.key] = &driver.ListObject{Key: w.key, ModTime: time.Now(), Size: int64(w.Len())}
		return nil
	})
}

func (b disk) Delete(_ context.Context, key string, _ *driver.DeleteOptions) error {
	return b.do(func() error {
		if b.bodies[key] == nil {
			return errAbsent
		}
		delete(b.bodies, key)
		delete(b.objects, key)
		return nil
	})
}

var _ connect.Eraser = (*destination)(nil)
