package vfs

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
)

type cacheKey struct {
	id    string
	block int64
}

type cacheEnt struct {
	key  cacheKey
	size int64
	elem *list.Element
}

// Cache is a bounded LRU disk slab cache for ranged reads.
type Cache struct {
	dir       string
	maxBytes  int64
	blockSize int64
	mu        sync.Mutex
	used      int64
	order     *list.List
	items     map[cacheKey]*cacheEnt
	hits      int64
	misses    int64
}

func newCache(dir string, maxBytes, blockSize int64) (*Cache, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultCacheSize
	}
	if blockSize <= 0 {
		blockSize = DefaultBlockSize
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &Cache{
		dir:       dir,
		maxBytes:  maxBytes,
		blockSize: blockSize,
		order:     list.New(),
		items:     make(map[cacheKey]*cacheEnt),
	}, nil
}

func (c *Cache) blockPath(k cacheKey) string {
	sum := sha256.Sum256([]byte(k.id))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:8]), itoa64(k.block))
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [32]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func (c *Cache) Get(id string, block int64) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := cacheKey{id: id, block: block}
	ent, ok := c.items[k]
	if !ok {
		c.misses++
		return nil, false
	}
	data, err := os.ReadFile(c.blockPath(k))
	if err != nil {
		c.removeLocked(k)
		c.misses++
		return nil, false
	}
	c.order.MoveToFront(ent.elem)
	c.hits++
	return data, true
}

func (c *Cache) Put(id string, block int64, data []byte) {
	if len(data) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := cacheKey{id: id, block: block}
	p := c.blockPath(k)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return
	}
	if err := os.WriteFile(p, data, 0600); err != nil {
		return
	}
	if ent, ok := c.items[k]; ok {
		c.used -= ent.size
		ent.size = int64(len(data))
		c.used += ent.size
		c.order.MoveToFront(ent.elem)
	} else {
		ent := &cacheEnt{key: k, size: int64(len(data))}
		ent.elem = c.order.PushFront(k)
		c.items[k] = ent
		c.used += ent.size
	}
	c.evictLocked()
}

func (c *Cache) Invalidate(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.items {
		if k.id == id {
			c.removeLocked(k)
		}
	}
}

func (c *Cache) evictLocked() {
	for c.used > c.maxBytes && c.order.Len() > 0 {
		back := c.order.Back()
		if back == nil {
			return
		}
		c.removeLocked(back.Value.(cacheKey))
	}
}

func (c *Cache) removeLocked(k cacheKey) {
	ent, ok := c.items[k]
	if !ok {
		return
	}
	c.order.Remove(ent.elem)
	delete(c.items, k)
	c.used -= ent.size
	_ = os.Remove(c.blockPath(k))
}

func (c *Cache) Used() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

func (c *Cache) Wipe() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = make(map[cacheKey]*cacheEnt)
	c.order.Init()
	c.used = 0
	return os.RemoveAll(c.dir)
}

func (c *Cache) Stats() (hits, misses, used int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.used
}
