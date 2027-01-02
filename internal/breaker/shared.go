package breaker

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// Store keeps shared breaker state. The reference implementation is Redis
// (internal/state); every call is bounded by SharedOptions.Timeout.
type Store interface {
	// LoadBreaker returns the stored state; ok is false when none exists.
	LoadBreaker(ctx context.Context, name string) (d Data, ok bool, err error)
	// CASBreaker stores d if the stored generation still equals expectGen
	// (0 when nothing is stored).
	CASBreaker(ctx context.Context, name string, expectGen uint64, d Data) (bool, error)
	// AddBreakerSample counts one sample in the window bucket starting at
	// bucketMS and in the generation total.
	AddBreakerSample(ctx context.Context, name string, gen uint64, bucketMS int64, ok bool, ttl time.Duration) error
	// BreakerCounts sums the given window buckets and the generation total.
	BreakerCounts(ctx context.Context, name string, gen uint64, bucketsMS []int64) (winOK, winFail, genOK, genFail int, err error)
	// TryBreakerProbe claims the single cluster-wide probe of a generation.
	TryBreakerProbe(ctx context.Context, name string, gen uint64, ttl time.Duration) (bool, error)
	// ReleaseBreakerProbe gives the probe claim of a generation back.
	ReleaseBreakerProbe(ctx context.Context, name string, gen uint64) error
}

// SharedOptions tune shared breakers.
type SharedOptions struct {
	// Refresh is how long a process trusts its cached copy (default 5s).
	Refresh time.Duration
	// Timeout bounds each store call (default 200ms).
	Timeout time.Duration
	// ProbeTTL frees a probe claim whose holder vanished (default 2m).
	ProbeTTL time.Duration
	// Sync records samples inline instead of in the background (tests).
	Sync bool
	// OnError is called for every store error (metrics).
	OnError func(op string, err error)
}

func (o SharedOptions) withDefaults() SharedOptions {
	if o.Refresh <= 0 {
		o.Refresh = 5 * time.Second
	}
	if o.Timeout <= 0 {
		o.Timeout = 200 * time.Millisecond
	}
	if o.ProbeTTL <= 0 {
		o.ProbeTTL = 2 * time.Minute
	}
	return o
}

// Shared is a cluster-wide breaker kept in a Store. Every replica sees the
// same state and the same adaptive share. When the store is unavailable it
// keeps the last state it read and, if it never read one, stays closed
// (fail-open).
type Shared struct {
	name  string
	store Store
	opts  SharedOptions

	mu          sync.Mutex
	cfg         config.BreakerConfig
	d           Data
	loadedAt    time.Time
	probeDenied uint64 // generation whose probe another replica holds
	refreshing  atomic.Bool
}

func newShared(name string, cfg config.BreakerConfig, store Store, opts SharedOptions) *Shared {
	return &Shared{name: name, store: store, opts: opts, cfg: cfg, d: initial(cfg)}
}

func (s *Shared) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.opts.Timeout)
}

func (s *Shared) fail(op string, err error) {
	if err != nil && s.opts.OnError != nil {
		s.opts.OnError(op, err)
	}
}

// refresh reloads the stored state.
func (s *Shared) refresh() {
	ctx, cancel := s.ctx()
	defer cancel()
	d, ok, err := s.store.LoadBreaker(ctx, s.name)
	if err != nil {
		s.fail("load", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadedAt = time.Now()
	if ok && d.Gen >= s.d.Gen {
		s.d = d
	}
}

// data returns the cached state, refreshing it in the background when old.
func (s *Shared) data() Data {
	s.mu.Lock()
	d, stale := s.d, time.Since(s.loadedAt) > s.opts.Refresh
	s.mu.Unlock()
	if stale && s.refreshing.CompareAndSwap(false, true) {
		go func() {
			defer s.refreshing.Store(false)
			s.refresh()
		}()
	}
	return d
}

func (s *Shared) config() config.BreakerConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// State returns the cached state.
func (s *Shared) State(now time.Time) State { return s.data().view(now) }

// Allowed mirrors Breaker.Allowed.
func (s *Shared) Allowed(now time.Time) bool {
	d := s.data()
	switch d.view(now) {
	case Open:
		return false
	case HalfOpen:
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.probeDenied != d.Gen
	}
	return true
}

// Factor mirrors Breaker.Factor.
func (s *Shared) Factor(now time.Time) float64 { return s.data().factor(s.config(), now) }

type sharedPermit struct {
	s     *Shared
	gen   uint64
	state State
	probe bool
}

func (s *Shared) acquire(now time.Time) (*sharedPermit, bool) {
	d := s.data()
	switch d.view(now) {
	case Open:
		return nil, false
	case HalfOpen:
		s.mu.Lock()
		denied := s.probeDenied == d.Gen
		s.mu.Unlock()
		if denied {
			return nil, false
		}
		ctx, cancel := s.ctx()
		ok, err := s.store.TryBreakerProbe(ctx, s.name, d.Gen, s.opts.ProbeTTL)
		cancel()
		if err != nil {
			// Fail open: send without deciding cluster health.
			s.fail("probe", err)
			return nil, true
		}
		if !ok {
			s.mu.Lock()
			s.probeDenied = d.Gen
			s.mu.Unlock()
			return nil, false
		}
		return &sharedPermit{s: s, gen: d.Gen, state: HalfOpen, probe: true}, true
	}
	return &sharedPermit{s: s, gen: d.Gen, state: d.State}, true
}

func (p *sharedPermit) done(now time.Time, c outcome.Class) {
	counts := p.s.config().Counts(c)
	if !p.probe && c != outcome.OK && !counts {
		return
	}
	if p.probe && c != outcome.OK && !counts {
		// A neutral probe (cancelled, rejected request) decides nothing:
		// give the claim back so the next request can probe.
		release := func() {
			ctx, cancel := p.s.ctx()
			defer cancel()
			p.s.fail("probe_release", p.s.store.ReleaseBreakerProbe(ctx, p.s.name, p.gen))
		}
		if p.s.opts.Sync {
			release()
		} else {
			go release()
		}
		return
	}
	if p.s.opts.Sync {
		p.s.record(p, now, c)
		return
	}
	go p.s.record(p, now, c)
}

// record writes one outcome and applies any resulting transition.
func (s *Shared) record(p *sharedPermit, now time.Time, c outcome.Class) {
	cfg := s.config()
	ctx, cancel := context.WithTimeout(context.Background(), 2*s.opts.Timeout)
	defer cancel()
	stored, ok, err := s.store.LoadBreaker(ctx, s.name)
	if err != nil {
		s.fail("load", err)
		return
	}
	if !ok {
		stored = initial(cfg)
	}
	if stored.Gen != p.gen {
		s.adopt(stored)
		return
	}
	next := stored
	changed := false
	if p.probe {
		changed = next.probeDone(cfg, now, c)
	} else {
		width := time.Duration(cfg.WindowMS) * time.Millisecond / buckets
		start := now.Truncate(width)
		if err := s.store.AddBreakerSample(ctx, s.name, p.gen, start.UnixMilli(), c == outcome.OK, 2*time.Duration(cfg.WindowMS)*time.Millisecond+time.Hour); err != nil {
			s.fail("sample", err)
			return
		}
		if c == outcome.OK && next.State == Closed {
			return // successes never trip a closed breaker
		}
		starts := make([]int64, buckets)
		for i := range starts {
			starts[i] = start.Add(-time.Duration(i) * width).UnixMilli()
		}
		var n counts
		n.winOK, n.winFail, n.genOK, n.genFail, err = s.store.BreakerCounts(ctx, s.name, p.gen, starts)
		if err != nil {
			s.fail("counts", err)
			return
		}
		changed = next.evaluate(cfg, now, n)
	}
	if !changed {
		return
	}
	next.opened(c)
	won, err := s.store.CASBreaker(ctx, s.name, stored.Gen, next)
	if err != nil {
		s.fail("cas", err)
		return
	}
	if won {
		s.adopt(next)
		return
	}
	// Another replica moved first; take whatever it wrote.
	if d, ok, err := s.store.LoadBreaker(ctx, s.name); err == nil && ok {
		s.adopt(d)
	}
}

func (s *Shared) adopt(d Data) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Gen >= s.d.Gen {
		s.d = d
		s.loadedAt = time.Now()
	}
}

func (s *Shared) setConfig(cfg config.BreakerConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
}
