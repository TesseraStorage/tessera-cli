package siastorage

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	minWindow = 16
	maxWindow = 1024

	riseMargin = 0.10

	declineMargin = 0.25

	emaAlpha = 0.20

	confirmWindows = 2

	probeInterval = 8

	maxInflightLimit = 1 << 20
)

func clampBufferBudget(budget, permitsEach int) int {
	return min(budget, max(maxInflightLimit/max(permitsEach, 1), 1))
}

type samplePermit struct {
	generation uint64
}

type inflightController struct {
	floor    int
	capacity int
	scale    int
	log      *zap.Logger

	mu    sync.Mutex
	limit int

	probing     bool
	completions int
	successes   int
	elapsed     float64

	prevGoodput float64
	prevLimit   int
	goodputEMA  float64
	strikes     int
	steadyRun   int

	generation uint64
}

func newInflightController(initial, floor, capacity, scale int, log *zap.Logger) *inflightController {
	capacity = min(max(capacity, 1), maxInflightLimit)
	floor = min(max(floor, 1), capacity)
	limit := min(max(initial, floor), capacity)
	return &inflightController{
		floor:    floor,
		capacity: capacity,
		scale:    min(max(scale, 1), maxWindow),
		log:      log,

		limit:     limit,
		probing:   true,
		prevLimit: limit,
	}
}

func (c *inflightController) currentLimit() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limit
}

func (c *inflightController) sample() samplePermit {
	c.mu.Lock()
	defer c.mu.Unlock()
	return samplePermit{generation: c.generation}
}

func (c *inflightController) window() int {
	if c.probing {
		return minWindow
	}
	return min(max(c.limit*c.scale, minWindow), maxWindow)
}

func (c *inflightController) record(permit samplePermit, elapsed time.Duration, ok bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	if permit.generation != c.generation {

		return 0
	}
	c.completions++
	if ok {
		c.successes++
	}
	c.elapsed += elapsed.Seconds()
	if c.completions < c.window() {
		return 0
	}

	old, goodput := c.limit, 0.0
	if c.elapsed > 0 {
		goodput = float64(c.successes) * float64(old) / c.elapsed
	}
	c.completions, c.successes, c.elapsed = 0, 0, 0

	var adverse bool
	if c.prevGoodput > 0 {
		if c.probing {

			adverse = goodput < c.prevGoodput*(1+riseMargin)
		} else {

			adverse = old == c.prevLimit && goodput < c.goodputEMA*(1-declineMargin)
		}
	}
	if adverse && c.strikes+1 < confirmWindows {
		c.strikes++
		return 0
	}
	c.strikes = 0

	doubled := min(old*2, c.capacity)
	switch {
	case c.prevGoodput <= 0:
		c.limit = doubled
		c.prevGoodput = goodput

	case !adverse && c.probing:
		c.limit = doubled
		c.prevGoodput = goodput

	case !adverse:
		c.goodputEMA = emaAlpha*goodput + (1-emaAlpha)*c.goodputEMA
		c.steadyRun++
		if c.steadyRun >= probeInterval && old < c.capacity {

			c.steadyRun = 0
			c.probing = true
			c.limit = doubled
		}
		c.prevGoodput = goodput

	case c.probing:
		c.limit = min(max(c.prevLimit, c.floor), c.capacity)
		c.probing = false
		c.goodputEMA = goodput
		c.prevGoodput = goodput
		c.steadyRun = 0

	default:
		c.limit = max(old/2, c.floor)
		c.probing = true
		c.prevGoodput = 0
		c.steadyRun = 0
	}
	c.prevLimit = old

	delta := c.limit - old
	if delta != 0 {
		c.generation++
		c.log.Debug("adjusted inflight limit",
			zap.Int("from", old),
			zap.Int("to", c.limit),
			zap.Bool("probing", c.probing),
			zap.Float64("goodput", goodput))
	}
	return delta
}

type inflightLimiter struct {
	controller *inflightController

	mu        sync.Mutex
	inflight  int
	committed int
	parked    int

	changed chan struct{}
}

func newInflightLimiter(initial, floor, capacity, scale int, log *zap.Logger) *inflightLimiter {
	return &inflightLimiter{
		controller: newInflightController(initial, floor, capacity, scale, log),
		changed:    make(chan struct{}),
	}
}

func (l *inflightLimiter) notify() {
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *inflightLimiter) wait(ctx context.Context, admit func() bool) bool {
	for {
		l.mu.Lock()
		if admit() {
			l.mu.Unlock()
			return true
		}

		changed := l.changed
		l.parked++
		l.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
		}

		l.mu.Lock()
		l.parked--
		l.mu.Unlock()
		if ctx.Err() != nil {
			return false
		}
	}
}

func (l *inflightLimiter) acquire(ctx context.Context) (release func(), ok bool) {
	if !l.wait(ctx, l.admit) {
		return nil, false
	}
	return l.release, true
}

func (l *inflightLimiter) tryAcquire() (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.admit() {
		return nil, false
	}
	return l.release, true
}

func (l *inflightLimiter) admit() bool {
	if l.inflight >= l.controller.currentLimit() {
		return false
	}
	l.inflight++
	return true
}

func (l *inflightLimiter) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inflight--
	l.notify()
}

func (l *inflightLimiter) commit(ctx context.Context, n int) (*commitment, bool) {
	admit := func() bool {
		if l.committed >= l.controller.currentLimit()+n || l.committed+n > l.controller.capacity {
			return false
		}
		l.committed += n
		return true
	}
	if !l.wait(ctx, admit) {
		return nil, false
	}
	return &commitment{limiter: l, remaining: n}, true
}

func (l *inflightLimiter) sample() samplePermit {
	return l.controller.sample()
}

func (l *inflightLimiter) record(permit samplePermit, elapsed time.Duration, ok bool) {
	delta := l.controller.record(permit, elapsed, ok)
	if delta <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.notify()
}

type commitment struct {
	limiter   *inflightLimiter
	remaining int
}

func (c *commitment) releaseOne() {
	c.limiter.mu.Lock()
	defer c.limiter.mu.Unlock()
	c.free(1)
}

func (c *commitment) releaseAll() {
	c.limiter.mu.Lock()
	defer c.limiter.mu.Unlock()
	c.free(c.remaining)
}

func (c *commitment) free(n int) {
	if n = min(n, c.remaining); n == 0 {
		return
	}
	c.remaining -= n
	c.limiter.committed -= n

	c.limiter.notify()
}
