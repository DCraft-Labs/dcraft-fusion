package dropbox

import (
	"hash/fnv"
	"path"
	"strings"
	"sync"
)

// tree remembers in memory which file is at which path, because Dropbox tells about a deletion only
// the path. Paths are kept as sums, which saves most of the memory. After a start it fills while
// everything is compared.
type tree struct {
	mu    sync.Mutex
	at    map[uint64]leaf
	place map[string]uint64 // by ID
	begun bool              // a listing of this process began at its beginning
	full  bool              // and ended
}

type leaf struct {
	id     string // "" for a folder that was not named itself
	up     uint64
	folder bool
}

// sum is 0 for the folder itself.
func sum(p string) uint64 {
	if p = strings.TrimSuffix(p, "/"); p == "" || p == "." {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(p))
	return h.Sum64()
}

// apply takes entries in their order, as list_folder in files.stone asks for, and returns the
// files that are no longer anywhere in this space.
func (t *tree) apply(entries []entry) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.at == nil {
		t.at, t.place = map[uint64]leaf{}, map[string]uint64{}
	}
	var lost []string
	for _, e := range entries {
		if e.Path == "" {
			continue
		}
		at := sum(e.Path)
		old, there := t.at[at]
		if there && (e.Tag == "deleted" || e.Tag == "file" && old.id != e.ID) {
			lost = append(lost, t.cut(at, old)...)
		}
		if e.Tag != "file" && e.Tag != "folder" {
			continue
		}
		if was, ok := t.place[e.ID]; ok && was != at && t.at[was].id == e.ID { // it moved
			if one := t.at[was]; one.folder {
				one.id = "" // what is in it moves with entries of its own
				t.at[was] = one
			} else {
				delete(t.at, was)
			}
		}
		t.at[at] = leaf{e.ID, t.above(e.Path), e.Tag == "folder"}
		t.place[e.ID] = at
	}
	out := lost[:0]
	for _, id := range lost {
		if _, ok := t.place[id]; !ok {
			out = append(out, id)
		}
	}
	return out
}

// above returns the folder of a path and makes sure that all folders up to the top are known.
func (t *tree) above(p string) uint64 {
	first := sum(path.Dir(p))
	for p = path.Dir(p); sum(p) != 0; p = path.Dir(p) {
		if _, ok := t.at[sum(p)]; ok {
			break
		}
		t.at[sum(p)] = leaf{up: sum(path.Dir(p)), folder: true}
	}
	return first
}

// cut forgets an entry and what is in it, and returns the files among them.
func (t *tree) cut(top uint64, one leaf) (files []string) {
	gone := []uint64{top}
	if one.folder {
		for at := range t.at {
			for n, up := 0, t.at[at].up; up != 0 && n < 1000; n, up = n+1, t.at[up].up {
				if up == top {
					gone = append(gone, at)
					break
				}
			}
		}
	}
	for _, at := range gone {
		l := t.at[at]
		delete(t.at, at)
		if l.id != "" && t.place[l.id] == at {
			if delete(t.place, l.id); !l.folder {
				files = append(files, l.id)
			}
		}
	}
	return files
}

// parent returns the ID of the folder that a path is in, "" when it is the space itself.
func (t *tree) parent(p string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.at[sum(path.Dir(p))].id
}

func (t *tree) has(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.place[id]
	return ok
}

func (t *tree) begin() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.begun = true
}

func (t *tree) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.full = t.begun
}

// empty forgets everything and returns all files, and whether these were really all.
func (t *tree) empty() (files []string, all bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, at := range t.place {
		if !t.at[at].folder {
			files = append(files, id)
		}
	}
	all = t.full
	t.at, t.place, t.begun, t.full = nil, nil, false, false
	return files, all
}
