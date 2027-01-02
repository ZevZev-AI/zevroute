package breaker

import (
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
)

// Guard is the breaker set for one target: always a local breaker, plus a
// shared one when the target's breaker uses state: shared and a store is
// configured. The target is allowed only when both allow it, and its
// adaptive share is the smaller factor.
type Guard struct {
	local  *Breaker
	shared *Shared
}

// State returns the most restrictive state.
func (g *Guard) State(now time.Time) State {
	s := g.local.State(now)
	if g.shared == nil {
		return s
	}
	return worst(s, g.shared.State(now))
}

func worst(a, b State) State {
	rank := map[State]int{Closed: 0, Ramping: 1, HalfOpen: 2, Open: 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// Allowed reports whether the planner may use the target.
func (g *Guard) Allowed(now time.Time) bool {
	if !g.local.Allowed(now) {
		return false
	}
	return g.shared == nil || g.local.cfg.Disabled || g.shared.Allowed(now)
}

// Busy reports whether the target is kept from being used by overload alone,
// and how long until it may be tried again. It is meant for a target that
// Allowed or Acquire just refused.
func (g *Guard) Busy(now time.Time) (time.Duration, bool) {
	g.local.mu.Lock()
	d := g.local.d
	g.local.mu.Unlock()
	wait, busy := d.busy(now)
	if g.shared == nil {
		return wait, busy
	}
	sd := g.shared.data()
	sw, sb := sd.busy(now)
	// A breaker that is not open is no reason either way.
	if d.State != Open {
		return sw, sb
	}
	if sd.State != Open {
		return wait, busy
	}
	return max(wait, sw), busy && sb
}

// Factor is the adaptive share factor in [0, 1].
func (g *Guard) Factor(now time.Time) float64 {
	f := g.local.Factor(now)
	if g.shared != nil && !g.local.cfg.Disabled {
		f = min(f, g.shared.Factor(now))
	}
	return f
}

// Acquire is called immediately before sending.
func (g *Guard) Acquire(now time.Time) (Permit, bool) {
	lp, ok := g.local.acquire(now)
	if !ok {
		return Permit{}, false
	}
	var p Permit
	if lp != nil {
		p.parts = append(p.parts, lp)
		p.probe = lp.probe
	}
	if g.shared != nil && !g.local.cfg.Disabled {
		sp, ok := g.shared.acquire(now)
		if !ok {
			// Release the local permit without a health sample.
			if lp != nil && lp.probe {
				g.local.mu.Lock()
				if lp.gen == g.local.d.Gen {
					g.local.probeInFlight = false
				}
				g.local.mu.Unlock()
			}
			return Permit{}, false
		}
		if sp != nil {
			p.parts = append(p.parts, sp)
			p.probe = p.probe || sp.probe
		}
	}
	return p, true
}

// Status is one target's breaker view for the admin API.
type Status struct {
	State  State   `json:"state"`
	Local  State   `json:"local"`
	Shared State   `json:"shared,omitempty"`
	Factor float64 `json:"factor"`
}

// Registry holds one guard per target name.
type Registry struct {
	mu     sync.Mutex
	m      map[string]*Guard
	store  Store
	shared SharedOptions
}

// NewRegistry creates an empty registry with process-local breakers only.
func NewRegistry() *Registry { return &Registry{m: map[string]*Guard{}} }

// UseShared enables state: shared breakers backed by store.
func (r *Registry) UseShared(store Store, opts SharedOptions) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store, r.shared = store, opts.withDefaults()
}

// Get returns the guard for name, creating it or updating its configuration
// while keeping state.
func (r *Registry) Get(name string, cfg config.BreakerConfig) *Guard {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.m[name]
	if !ok {
		g = &Guard{local: newBreaker(cfg)}
		r.m[name] = g
	} else {
		g.local.setConfig(cfg)
	}
	switch {
	case cfg.State == "shared" && r.store != nil && g.shared == nil:
		g.shared = newShared(name, cfg, r.store, r.shared)
	case cfg.State == "shared" && g.shared != nil:
		g.shared.setConfig(cfg)
	case cfg.State != "shared":
		g.shared = nil
	}
	return g
}

// Snapshot returns each target's breaker status.
func (r *Registry) Snapshot(now time.Time) map[string]Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]Status, len(r.m))
	for k, g := range r.m {
		st := Status{State: g.State(now), Local: g.local.State(now), Factor: g.Factor(now)}
		if g.shared != nil {
			st.Shared = g.shared.State(now)
		}
		out[k] = st
	}
	return out
}
