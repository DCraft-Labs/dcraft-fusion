package box

import (
	"strings"
	"sync"
)

// index remembers in memory who owns what and in which folder it is. Box tells only that a folder
// was deleted, not what was in it, and an item can move to another owner without a word about the
// old one. After a start it fills while everything is compared.
type index struct {
	mu          sync.Mutex
	at          map[string]spot // by key
	begun, full map[string]bool // by owner: a listing began at its beginning, and ended
}

type spot struct{ owner, parent string }

func (x *index) put(user string, e entry) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.at == nil {
		x.at = map[string]spot{}
	}
	x.at[key(e.Type, e.ID)] = spot{user, key("folder", e.Parent.ID)}
}

func (x *index) owner(key string) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.at[key].owner
}

func (x *index) begin(user string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.begun == nil {
		x.begun, x.full = map[string]bool{}, map[string]bool{}
	}
	x.begun[user] = true
}

// end notes that a listing came to its end. One that a former process began does not count.
func (x *index) end(user string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.begun[user] {
		x.full[user] = true
	}
}

func (x *index) complete(user string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.full[user]
}

// cut forgets an item and everything in it, and returns the files among them.
func (x *index) cut(top string) []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !strings.HasPrefix(top, "folder:") {
		delete(x.at, top)
		return []string{top}
	}
	return x.take(func(k string) bool {
		for n := 0; k != "" && n < 1000; n++ { // no circle can hold us
			if k == top {
				return true
			}
			k = x.at[k].parent
		}
		return false
	})
}

// all forgets everything of a person. What is asked next is no longer complete.
func (x *index) all(user string) []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.full, user)
	return x.take(func(k string) bool { return x.at[k].owner == user })
}

func (x *index) take(chosen func(string) bool) (files []string) {
	var gone []string
	for k := range x.at {
		if chosen(k) {
			gone = append(gone, k)
		}
	}
	for _, k := range gone {
		delete(x.at, k)
		if !strings.HasPrefix(k, "folder:") {
			files = append(files, k)
		}
	}
	return files
}
