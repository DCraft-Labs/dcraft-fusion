package webhook

import (
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"dcraft/platform/internal/connect/share"
)

var (
	// arriving counts the requests whose body is still on its way, by address. They hold little memory.
	arriving = &share.Share{All: 8192, Each: 2048}
	// inMemory counts the bytes of events that are not stored yet, by customer.
	inMemory = &share.Share{All: 192 << 20, Each: 64 << 20}
)

var (
	errFull = errors.New("too many events are waiting")
	errSlow = errors.New("the request was too slow")
)

const (
	atLeast  = 10 * time.Second // for every body
	slowest  = 64 << 10         // bytes in a second, for a longer one
	longest  = 30 * time.Second
	oneShare = 16 << 10 // so many events can wait at the same time that their senders need not
)

// held is a body in memory. It takes its share of the memory as it arrives, so that a sender
// who announces much and sends nothing takes nothing from others.
type held struct {
	who   string
	bytes []byte
	taken int64
}

func (h *held) Write(p []byte) (int, error) {
	for int64(len(h.bytes)+len(p)) > h.taken {
		if !inMemory.Take(h.who, oneShare) {
			return 0, errFull
		}
		h.taken += oneShare
	}
	h.bytes = append(h.bytes, p...)
	return len(p), nil
}

// more takes room for what is made of the body.
func (h *held) more(n int64) error {
	if !inMemory.Take(h.who, n) {
		return errFull
	}
	h.taken += n
	return nil
}

func (h *held) free() {
	inMemory.Give(h.who, h.taken)
	h.bytes, h.taken = nil, 0
}

// body reads a request within its time. free must be called, also after an error.
func (e *endpoint) body(w http.ResponseWriter, r *http.Request) (*held, error) {
	h := &held{who: e.customer}
	if !arriving.Take(e.path, 1) {
		return h, errFull
	}
	defer arriving.Give(e.path, 1)
	within := longest
	if n := r.ContentLength; n >= 0 {
		within = min(atLeast+time.Duration(n/slowest)*time.Second, longest)
	}
	c := http.NewResponseController(w)
	_ = c.SetReadDeadline(time.Now().Add(within))
	_, err := io.Copy(h, http.MaxBytesReader(w, r.Body, e.limit))
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return h, errSlow
	}
	// Otherwise the time of the body would also end the wait for the storing.
	_ = c.SetReadDeadline(time.Time{})
	return h, err
}
