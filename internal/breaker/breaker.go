// Package breaker is the one circuit breaker implementation: sliding-window
// failure ratio, fast trip on connection failures, single real-request probe
// in half-open, doubling cooldown, a stepped traffic ramp after recovery
// (adaptive share), and generation checks so stale results cannot clear a
// newer outage.
//
// The state machine is a serializable Data value plus pure transition
// functions, so the process-local breaker and the cluster-wide shared breaker
// (state: shared, kept in the StateStore) follow exactly the same rules.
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
	Ramping  State = "ramping"
)

// rampTripSamples is the minimum number of samples in a ramp step before
// the step's failure ratio may reopen the breaker.
const rampTripSamples = 5

// Data is the serializable state. HalfOpen is never stored: it is Open with
// an expired cooldown.
type Data struct {
	State      State  `json:"state"`
	Gen        uint64 `json:"gen"`
	OpenUntil  int64  `json:"open_until_ms,omitempty"`
	CooldownMS int64  `json:"cooldown_ms,omitempty"`
	Step       int    `json:"step,omitempty"`
	StepStart  int64  `json:"step_start_ms,omitempty"`
	// Overload: the failure that opened it was outcome.Overloaded. The
	// upstream is there, and only has too much to do.
	Overload bool `json:"overload,omitempty"`
}

// opened notes the outcome that caused a transition.
func (d *Data) opened(c outcome.Class) {
	d.Overload = d.State == Open && c == outcome.Overloaded
}

// busy reports whether an overload is why the target is not allowed now,
// and how long until it may be tried again.
func (d Data) busy(now time.Time) (time.Duration, bool) {
	return max(time.UnixMilli(d.OpenUntil).Sub(now), 0), d.State == Open && d.Overload
}

func initial(cfg config.BreakerConfig) Data {
	return Data{State: Closed, CooldownMS: int64(cfg.CooldownMS)}
}

// view is the observable state at now.
func (d Data) view(now time.Time) State {
	if d.State == Open && now.UnixMilli() >= d.OpenUntil {
		return HalfOpen
	}
	return d.State
}

// factor is the share of its declared weight an adaptive candidate keeps.
func (d Data) factor(cfg config.BreakerConfig, now time.Time) float64 {
	switch d.view(now) {
	case Open:
		return 0
	case HalfOpen:
		// Enough traffic to find a probe request.
		if len(cfg.RampSteps) > 0 {
			return float64(cfg.RampSteps[0]) / 100
		}
		return 0.05
	case Ramping:
		if d.Step < len(cfg.RampSteps) {
			return float64(cfg.RampSteps[d.Step]) / 100
		}
	}
	return 1
}

func (d *Data) open(cfg config.BreakerConfig, now time.Time, backoff bool) {
	if d.CooldownMS <= 0 {
		d.CooldownMS = int64(cfg.CooldownMS)
	}
	if backoff {
		d.CooldownMS *= 2
		if max := int64(cfg.MaxCooldownMS); d.CooldownMS > max {
			d.CooldownMS = max
		}
	}
	d.State = Open
	d.Gen++
	d.OpenUntil = now.UnixMilli() + d.CooldownMS
	d.Step, d.StepStart = 0, 0
}

func (d *Data) close(cfg config.BreakerConfig) {
	d.State = Closed
	d.Gen++
	d.CooldownMS = int64(cfg.CooldownMS)
	d.Step, d.StepStart = 0, 0
}

// probeDone applies the result of the half-open probe. It reports whether
// the state changed.
func (d *Data) probeDone(cfg config.BreakerConfig, now time.Time, c outcome.Class) bool {
	switch {
	case c == outcome.OK:
		if len(cfg.RampSteps) == 0 || cfg.RampSteps[0] >= 100 {
			d.close(cfg)
			return true
		}
		d.State = Ramping
		d.Gen++
		d.Step, d.StepStart = 0, now.UnixMilli()
		return true
	case cfg.Counts(c):
		d.open(cfg, now, true)
		return true
	}
	// Neutral outcomes (cancelled, rejected request) decide nothing.
	return false
}

// counts are the samples evaluate looks at: the sliding window (closed) and
// everything recorded in the current generation (ramp step).
type counts struct {
	winOK, winFail int
	genOK, genFail int
}

// evaluate applies sample-driven transitions.
func (d *Data) evaluate(cfg config.BreakerConfig, now time.Time, n counts) bool {
	switch d.State {
	case Closed:
		total := n.winOK + n.winFail
		if total >= cfg.MinSamples && total > 0 && float64(n.winFail)/float64(total) >= cfg.OpenRatio {
			d.open(cfg, now, false)
			return true
		}
	case Ramping:
		total := n.genOK + n.genFail
		if total >= rampTripSamples && float64(n.genFail)/float64(total) >= cfg.OpenRatio {
			// The recovery did not hold: back off further.
			d.open(cfg, now, true)
			return true
		}
		if now.UnixMilli()-d.StepStart >= int64(cfg.RampStepMS) && total >= cfg.RampMinSamples &&
			float64(n.genFail)/float64(total) < cfg.RampMaxFailRatio {
			d.Step++
			if d.Step >= len(cfg.RampSteps) || cfg.RampSteps[d.Step] >= 100 {
				d.close(cfg)
				return true
			}
			d.Gen++
			d.StepStart = now.UnixMilli()
			return true
		}
	}
	return false
}

// Permit is granted for one attempt and must be completed with Done.
type Permit struct {
	parts []permitPart
	probe bool
}

type permitPart interface {
	done(now time.Time, c outcome.Class)
}

// Probe reports whether this permit carries a half-open recovery probe.
func (p Permit) Probe() bool { return p.probe }

// Done records the attempt outcome.
func (p Permit) Done(now time.Time, c outcome.Class) {
	for _, part := range p.parts {
		part.done(now, c)
	}
}

const buckets = 10

type bucket struct {
	start     time.Time
	successes int
	failures  int
}

// Breaker is the process-local breaker for one target.
type Breaker struct {
	mu            sync.Mutex
	cfg           config.BreakerConfig
	d             Data
	window        [buckets]bucket
	genOK         int
	genFail       int
	fast          []time.Time
	probeInFlight bool
}

func newBreaker(cfg config.BreakerConfig) *Breaker {
	return &Breaker{cfg: cfg, d: initial(cfg)}
}

type localPermit struct {
	b     *Breaker
	gen   uint64
	probe bool
}

// State returns the current state.
func (b *Breaker) State(now time.Time) State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.d.view(now)
}

// Allowed is the planner's non-mutating check: false while open, or while a
// half-open probe is already in flight.
func (b *Breaker) Allowed(now time.Time) bool {
	if b.cfg.Disabled {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.d.view(now) {
	case Open:
		return false
	case HalfOpen:
		return !b.probeInFlight
	}
	return true
}

// Factor is the adaptive share factor in [0, 1].
func (b *Breaker) Factor(now time.Time) float64 {
	if b.cfg.Disabled {
		return 1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.d.factor(b.cfg, now)
}

func (b *Breaker) acquire(now time.Time) (*localPermit, bool) {
	if b.cfg.Disabled {
		return nil, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.d.view(now) {
	case Open:
		return nil, false
	case HalfOpen:
		if b.probeInFlight {
			return nil, false
		}
		b.probeInFlight = true
		return &localPermit{b: b, gen: b.d.Gen, probe: true}, true
	}
	return &localPermit{b: b, gen: b.d.Gen}, true
}

// Acquire is called immediately before sending. It returns false when the
// target must be skipped.
func (b *Breaker) Acquire(now time.Time) (Permit, bool) {
	lp, ok := b.acquire(now)
	if !ok || lp == nil {
		return Permit{}, ok
	}
	return Permit{parts: []permitPart{lp}, probe: lp.probe}, true
}

func (p *localPermit) done(now time.Time, c outcome.Class) {
	b := p.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.probe {
		if p.gen != b.d.Gen {
			return
		}
		b.probeInFlight = false
		if b.d.probeDone(b.cfg, now, c) {
			b.d.opened(c)
			b.reset()
		}
		return
	}
	if p.gen != b.d.Gen || (b.d.State != Closed && b.d.State != Ramping) {
		return
	}
	if c != outcome.OK && !b.cfg.Counts(c) {
		return
	}
	bk := b.bucket(now)
	if c == outcome.OK {
		bk.successes++
		b.genOK++
		if b.d.State == Closed {
			return // successes never trip a closed breaker
		}
	} else {
		bk.failures++
		b.genFail++
	}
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
			b.d.open(b.cfg, now, b.d.State == Ramping)
			b.d.opened(c)
			b.reset()
			return
		}
	}
	ok, fail := b.totals(now)
	if b.d.evaluate(b.cfg, now, counts{winOK: ok, winFail: fail, genOK: b.genOK, genFail: b.genFail}) {
		b.d.opened(c)
		b.reset()
	}
}

// reset clears samples after a generation change.
func (b *Breaker) reset() {
	b.window = [buckets]bucket{}
	b.genOK, b.genFail = 0, 0
	b.fast = nil
	b.probeInFlight = false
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

func (b *Breaker) setConfig(cfg config.BreakerConfig) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cfg.Equal(cfg) {
		return
	}
	b.cfg = cfg
	if b.d.State == Closed {
		b.d.CooldownMS = int64(cfg.CooldownMS)
	}
	if b.d.State == Ramping && b.d.Step >= len(cfg.RampSteps) {
		b.d.close(cfg)
		b.reset()
	}
}
