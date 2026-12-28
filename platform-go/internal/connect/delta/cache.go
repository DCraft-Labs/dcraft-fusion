package delta

import (
	"slices"
	"sync"
)

// keyCache holds the hashes of the keys of data files, which never change. It forgets the files
// that were used longest ago. One cache serves the whole process, so its size is known.
type keyCache struct {
	mu    sync.Mutex
	room  int // hashes of 16 bytes
	used  int
	clock int
	files map[string]*cached
}

type cached struct {
	list []hash
	at   int
}

var remembered = &keyCache{room: 4 << 20, files: map[string]*cached{}}

// keys is the part of the cache for one table with its key columns.
type keys struct {
	c     *keyCache
	table string
}

func (k keys) get(path string) []hash {
	c := k.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.files[k.table+path]; f != nil {
		c.clock++
		f.at = c.clock
		return f.list
	}
	return nil
}

func (k keys) put(path string, list []hash) {
	c := k.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if path = k.table + path; len(list) > c.room/4 || c.files[path] != nil {
		return
	}
	for c.used+len(list) > c.room {
		oldest := ""
		for p, f := range c.files {
			if oldest == "" || f.at < c.files[oldest].at {
				oldest = p
			}
		}
		c.used -= len(c.files[oldest].list)
		delete(c.files, oldest)
	}
	c.clock++
	c.files[path], c.used = &cached{slices.Clip(list), c.clock}, c.used+len(list)
}
