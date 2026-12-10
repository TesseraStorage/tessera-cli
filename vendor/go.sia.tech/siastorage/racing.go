package siastorage

import "sync"

const (
	raceFactor = 1.5

	raceWindow = 3
)

type changeCounter struct {
	mu sync.Mutex
	v  int
	ch chan struct{}
}

func newChangeCounter(v int) *changeCounter {
	return &changeCounter{v: v, ch: make(chan struct{})}
}

func (c *changeCounter) add(delta int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.v += delta
	close(c.ch)
	c.ch = make(chan struct{})
	return c.v
}

func (c *changeCounter) load() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.v
}

func (c *changeCounter) snapshot() (int, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.v, c.ch
}
