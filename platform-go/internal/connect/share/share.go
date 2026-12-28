// Package share divides something scarce, such as memory, among the customers of one service.
package share

import (
	"context"
	"sync"
	"time"
)

// Share gives nobody more than Each, and all together no more than All.
type Share struct {
	All, Each int64

	mu   sync.Mutex
	used int64
	by   map[string]int64
}

func (s *Share) Take(who string, n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used+n > s.All || s.by[who]+n > s.Each {
		return false
	}
	if s.by == nil {
		s.by = map[string]int64{}
	}
	s.used, s.by[who] = s.used+n, s.by[who]+n
	return true
}

func (s *Share) Give(who string, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used -= n
	if s.by[who] -= n; s.by[who] <= 0 {
		delete(s.by, who)
	}
}

// Wait takes n as soon as it is free, and says false when that did not happen in time.
func (s *Share) Wait(ctx context.Context, who string, n int64, most time.Duration) bool {
	for end := time.Now().Add(most); ; {
		if s.Take(who, n) {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Used is what is taken now, by all and by how many.
func (s *Share) Used() (n int64, by int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used, len(s.by)
}
