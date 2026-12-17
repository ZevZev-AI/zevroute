// Package admission is layer L1: per-instance and per-scene concurrency,
// priority-based shedding and draining. Rejections here never reach an
// upstream, so callers may safely retry them elsewhere.
package admission

import (
	"sync"
	"sync/atomic"
)

// Controller admits requests.
type Controller struct {
	limit    int
	mu       sync.Mutex
	inflight int
	scenes   map[string]int
	draining atomic.Bool
}

// New creates a controller with an instance-wide limit.
func New(limit int) *Controller {
	return &Controller{limit: limit, scenes: map[string]int{}}
}

// Drain stops admitting new work.
func (c *Controller) Drain() { c.draining.Store(true) }

// Draining reports whether the instance is draining.
func (c *Controller) Draining() bool { return c.draining.Load() }

// Inflight returns the current instance inflight count.
func (c *Controller) Inflight() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inflight
}

// Acquire returns a release func, or a non-empty rejection reason.
func (c *Controller) Acquire(scene string, sceneLimit int, priority string) (func(), string) {
	if c.draining.Load() {
		return nil, "draining"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight >= c.limit {
		return nil, "instance_full"
	}
	usage := float64(c.inflight) / float64(c.limit)
	switch {
	case priority == "batch" && usage >= 0.8:
		return nil, "shed_batch"
	case priority == "standard" && usage >= 0.95:
		return nil, "shed_standard"
	}
	if sceneLimit > 0 && c.scenes[scene] >= sceneLimit {
		return nil, "scene_full"
	}
	c.inflight++
	c.scenes[scene]++
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.inflight--
			c.scenes[scene]--
			c.mu.Unlock()
		})
	}, ""
}
