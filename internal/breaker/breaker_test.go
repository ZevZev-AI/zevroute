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
	c.RampSteps = nil // recovery closes directly; the ramp has its own tests
	return c
}

func record(b *Guard, now time.Time, c outcome.Class) {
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

func rampCfg() config.BreakerConfig {
	c := cfg()
	c.RampSteps, c.RampStepMS, c.RampMinSamples, c.RampMaxFailRatio = []int{10, 50, 100}, 1000, 4, 0.25
	return c
}

// tripAndRecover opens b at now and returns the time the probe succeeded.
func tripAndRecover(t *testing.T, b *Guard, now time.Time) time.Time {
	t.Helper()
	for i := 0; i < 4; i++ {
		record(b, now, outcome.Unavailable)
	}
	if b.Factor(now) != 0 {
		t.Fatal("open breaker must have factor 0")
	}
	later := now.Add(1100 * time.Millisecond)
	if f := b.Factor(later); f != 0.1 {
		t.Fatalf("half-open factor = %v, want first step", f)
	}
	p, ok := b.Acquire(later)
	if !ok || !p.Probe() {
		t.Fatal("expected probe")
	}
	p.Done(later, outcome.OK)
	return later
}

func TestRampStepsAfterRecovery(t *testing.T) {
	b := NewRegistry().Get("t", rampCfg())
	at := tripAndRecover(t, b, time.Unix(100, 0))
	if b.State(at) != Ramping || b.Factor(at) != 0.1 {
		t.Fatalf("state=%s factor=%v", b.State(at), b.Factor(at))
	}
	// Enough samples but the step is not old enough: stay.
	for i := 0; i < 4; i++ {
		record(b, at.Add(100*time.Millisecond), outcome.OK)
	}
	if b.Factor(at) != 0.1 {
		t.Fatal("step must last ramp_step_ms")
	}
	at = at.Add(1100 * time.Millisecond)
	record(b, at, outcome.OK)
	if b.Factor(at) != 0.5 {
		t.Fatalf("factor = %v, want 0.5", b.Factor(at))
	}
	// New step: samples restart, so it needs 4 more samples and 1s.
	at = at.Add(1100 * time.Millisecond)
	record(b, at, outcome.OK)
	if b.Factor(at) != 0.5 {
		t.Fatal("new step needs its own samples")
	}
	for i := 0; i < 3; i++ {
		record(b, at, outcome.OK)
	}
	if b.State(at) != Closed || b.Factor(at) != 1 {
		t.Fatalf("reaching 100%% closes: state=%s factor=%v", b.State(at), b.Factor(at))
	}
}

func TestRampFailureReopensWithBackoff(t *testing.T) {
	b := NewRegistry().Get("t", rampCfg())
	at := tripAndRecover(t, b, time.Unix(100, 0))
	record(b, at, outcome.OK)
	record(b, at, outcome.OK)
	record(b, at, outcome.Unavailable)
	record(b, at, outcome.Unavailable)
	if b.State(at) != Ramping {
		t.Fatal("4 samples are below the ramp trip minimum")
	}
	record(b, at, outcome.Timeout)
	if b.State(at) != Open {
		t.Fatal("3/5 failures in a ramp step must reopen")
	}
	if b.Allowed(at.Add(1500 * time.Millisecond)) {
		t.Fatal("a failed ramp doubles the cooldown")
	}
	if !b.Allowed(at.Add(2100 * time.Millisecond)) {
		t.Fatal("expected half-open after the doubled cooldown")
	}
}

func TestRampOffClosesDirectly(t *testing.T) {
	c := rampCfg()
	c.RampSteps = nil
	b := NewRegistry().Get("t", c)
	at := tripAndRecoverNoRamp(t, b, time.Unix(100, 0))
	if b.State(at) != Closed {
		t.Fatal("without ramp steps a probe success closes")
	}
}

func tripAndRecoverNoRamp(t *testing.T, b *Guard, now time.Time) time.Time {
	t.Helper()
	for i := 0; i < 4; i++ {
		record(b, now, outcome.Unavailable)
	}
	later := now.Add(1100 * time.Millisecond)
	p, ok := b.Acquire(later)
	if !ok || !p.Probe() {
		t.Fatal("expected probe")
	}
	p.Done(later, outcome.OK)
	return later
}

func TestSuccessNeverTripsClosed(t *testing.T) {
	b := NewRegistry().Get("t", cfg())
	now := time.Unix(100, 0)
	record(b, now, outcome.Unavailable)
	record(b, now, outcome.Unavailable)
	record(b, now, outcome.OK)
	record(b, now, outcome.OK) // 2/4 failures reached only through successes
	if b.State(now) != Closed {
		t.Fatal("a success must not open the breaker")
	}
}
