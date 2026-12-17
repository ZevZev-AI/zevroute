package breaker

import (
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

func cfg() config.BreakerConfig {
	c := config.DefaultBreaker
	c.MinSamples, c.OpenRatio, c.CooldownMS, c.MaxCooldownMS = 4, 0.5, 1000, 3000
	return c
}

func record(b *Breaker, now time.Time, c outcome.Class) {
	p, ok := b.Acquire(now)
	if !ok {
		panic("denied")
	}
	p.Done(now, c)
}

func TestRatioTripProbeAndBackoff(t *testing.T) {
	r := NewRegistry()
	b := r.Get("t", cfg())
	now := time.Unix(100, 0)
	record(b, now, outcome.OK)
	record(b, now, outcome.Unavailable)
	record(b, now, outcome.RequestInvalid) // neutral: not a health sample
	record(b, now, outcome.OK)
	record(b, now, outcome.OK)
	record(b, now, outcome.Timeout)
	if b.State(now) != Closed {
		t.Fatal("2/5 failures must stay closed")
	}
	record(b, now, outcome.Timeout)
	if b.State(now) != Open || b.Allowed(now) {
		t.Fatal("3/5 failures must open")
	}
	later := now.Add(1100 * time.Millisecond)
	probe, ok := b.Acquire(later)
	if !ok || !probe.Probe() {
		t.Fatal("expected a probe after cooldown")
	}
	if _, ok := b.Acquire(later); ok {
		t.Fatal("only one probe at a time")
	}
	probe.Done(later, outcome.Unavailable)
	if _, ok := b.Acquire(later.Add(1500 * time.Millisecond)); ok {
		t.Fatal("failed probe must double the cooldown (2s)")
	}
	p2, ok := b.Acquire(later.Add(2100 * time.Millisecond))
	if !ok || !p2.Probe() {
		t.Fatal("expected second probe")
	}
	p2.Done(later.Add(2100*time.Millisecond), outcome.OK)
	if b.State(later.Add(2200*time.Millisecond)) != Closed {
		t.Fatal("successful probe closes")
	}
}

func TestCancelledProbeIsNeutral(t *testing.T) {
	b := NewRegistry().Get("t", cfg())
	now := time.Unix(100, 0)
	for i := 0; i < 4; i++ {
		record(b, now, outcome.Unavailable)
	}
	later := now.Add(2 * time.Second)
	p, _ := b.Acquire(later)
	p.Done(later, outcome.Cancelled)
	if p2, ok := b.Acquire(later); !ok || !p2.Probe() {
		t.Fatal("cancelled probe must release the probe slot")
	}
}

func TestStaleSuccessCannotClearNewOutage(t *testing.T) {
	b := NewRegistry().Get("t", cfg())
	now := time.Unix(100, 0)
	old, _ := b.Acquire(now) // in flight before the outage
	for i := 0; i < 4; i++ {
		record(b, now, outcome.Unavailable)
	}
	old.Done(now, outcome.OK)
	if b.State(now) != Open {
		t.Fatal("stale success must not affect the open breaker")
	}
}

func TestFastTrip(t *testing.T) {
	c := cfg()
	c.FastTripCount, c.FastTripMS = 2, 10000
	b := NewRegistry().Get("t", c)
	now := time.Unix(100, 0)
	record(b, now, outcome.ConnectFailed)
	record(b, now, outcome.ConnectFailed)
	if b.State(now) != Open {
		t.Fatal("connect failures should fast-trip below min_samples")
	}
}
