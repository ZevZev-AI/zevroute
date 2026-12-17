// Package breaker is the one circuit breaker implementation: sliding-window
// failure ratio, fast trip on connection failures, single real-request probe
// in half-open, doubling cooldown and generation checks so stale results
// cannot clear a newer outage.
package breaker

import (
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// State of a breaker.
type State string

const (
	Closed   State = "closed"
	Open     State = "open"
	HalfOpen State = "half_open"
)

const buckets = 10

type bucket struct {
	start     time.Time
	successes int
	failures  int
}

// Breaker guards one target.
type Breaker struct {
	mu            sync.Mutex
	cfg           config.BreakerConfig
	state         State
	window        [buckets]bucket
	fast          []time.Time
	openUntil     time.Time
	cooldown      time.Duration
	probeInFlight bool
	gen           uint64
}

// Permit is granted for one attempt and must be completed with Done.
type Permit struct {
	b     *Breaker
	gen   uint64
	probe bool
}

// Probe reports whether this permit is the half-open recovery probe.
func (p Permit) Probe() bool { return p.probe }

func newBreaker(cfg config.BreakerConfig) *Breaker {
	return &Breaker{cfg: cfg, state: Closed, cooldown: time.Duration(cfg.CooldownMS) * time.Millisecond}
}

// State returns the current state, advancing an expired open breaker.
func (b *Breaker) State(now time.Time) State {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Open && !now.Before(b.openUntil) {
		return HalfOpen
	}
	return b.state
}

// Allowed is the planner's non-mutating check: false while open, or while a
// half-open probe is already in flight.
func (b *Breaker) Allowed(now time.Time) bool {
	if b == nil || b.cfg.Disabled {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		return !now.Before(b.openUntil)
	case HalfOpen:
		return !b.probeInFlight
	}
	return true
}

// Acquire is called immediately before sending. It returns false when the
// target must be skipped.
func (b *Breaker) Acquire(now time.Time) (Permit, bool) {
	if b == nil || b.cfg.Disabled {
		return Permit{}, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Open {
		if now.Before(b.openUntil) {
			return Permit{}, false
		}
		b.state = HalfOpen
		b.gen++
	}
	if b.state == HalfOpen {
		if b.probeInFlight {
			return Permit{}, false
		}
		b.probeInFlight = true
		return Permit{b: b, gen: b.gen, probe: true}, true
	}
	return Permit{b: b, gen: b.gen}, true
}

// Done records the attempt outcome.
func (p Permit) Done(now time.Time, c outcome.Class) {
	b := p.b
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.probe {
		if p.gen != b.gen || b.state != HalfOpen {
			return
		}
		b.probeInFlight = false
		switch {
		case c == outcome.OK:
			b.state = Closed
			b.gen++
			b.window = [buckets]bucket{}
			b.fast = nil
			b.cooldown = time.Duration(b.cfg.CooldownMS) * time.Millisecond
		case outcome.CountsFailure(c):
			b.cooldown *= 2
			if max := time.Duration(b.cfg.MaxCooldownMS) * time.Millisecond; b.cooldown > max {
				b.cooldown = max
			}
			b.open(now)
		}
		// Neutral outcomes (cancelled, rejected request) release the probe slot
		// without deciding health.
		return
	}
	if p.gen != b.gen || b.state != Closed {
		return
	}
	if c != outcome.OK && !outcome.CountsFailure(c) {
		return
	}
	bk := b.bucket(now)
	if c == outcome.OK {
		bk.successes++
		return
	}
	bk.failures++
	if c == outcome.ConnectFailed && b.cfg.FastTripCount > 0 {
		cut := now.Add(-time.Duration(b.cfg.FastTripMS) * time.Millisecond)
		kept := b.fast[:0]
		for _, t := range b.fast {
			if t.After(cut) {
				kept = append(kept, t)
			}
		}
		b.fast = append(kept, now)
		if len(b.fast) >= b.cfg.FastTripCount {
			b.open(now)
			return
		}
	}
	succ, fail := b.totals(now)
	if total := succ + fail; total >= b.cfg.MinSamples && total > 0 && float64(fail)/float64(total) >= b.cfg.OpenRatio {
		b.open(now)
	}
}

func (b *Breaker) open(now time.Time) {
	b.state = Open
	b.gen++
	b.openUntil = now.Add(b.cooldown)
	b.window = [buckets]bucket{}
	b.fast = nil
}

func (b *Breaker) width() time.Duration {
	return time.Duration(b.cfg.WindowMS) * time.Millisecond / buckets
}

func (b *Breaker) bucket(now time.Time) *bucket {
	w := b.width()
	start := now.Truncate(w)
	i := int(start.UnixNano()/int64(w)) % buckets
	if !b.window[i].start.Equal(start) {
		b.window[i] = bucket{start: start}
	}
	return &b.window[i]
}

func (b *Breaker) totals(now time.Time) (succ, fail int) {
	cut := now.Add(-time.Duration(b.cfg.WindowMS) * time.Millisecond)
	for _, bk := range b.window {
		if bk.start.After(cut) {
			succ += bk.successes
			fail += bk.failures
		}
	}
	return
}

// Registry holds one breaker per target name.
type Registry struct {
	mu sync.Mutex
	m  map[string]*Breaker
}

// NewRegistry creates an empty registry.
func NewRegistry() *Registry { return &Registry{m: map[string]*Breaker{}} }

// Get returns the breaker for name, creating it or updating its configuration
// while keeping state.
func (r *Registry) Get(name string, cfg config.BreakerConfig) *Breaker {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.m[name]
	if !ok {
		b = newBreaker(cfg)
		r.m[name] = b
		return b
	}
	b.mu.Lock()
	if b.cfg != cfg {
		b.cfg = cfg
		if b.state == Closed {
			b.cooldown = time.Duration(cfg.CooldownMS) * time.Millisecond
		}
	}
	b.mu.Unlock()
	return b
}

// Snapshot returns each breaker's state.
func (r *Registry) Snapshot(now time.Time) map[string]State {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]State, len(r.m))
	for k, b := range r.m {
		out[k] = b.State(now)
	}
	return out
}
