// Package budget is the single deadline model: one absolute deadline per
// request, sliced into stage and attempt windows. Nothing ever extends it.
package budget

import "time"

// Budget holds the request's absolute deadline.
type Budget struct {
	Deadline        time.Time
	MaxReserveRatio float64
}

// New computes deadline = min(now+sceneBudget, callerDeadline-skew).
func New(now time.Time, scene time.Duration, caller time.Time, skew time.Duration, maxReserveRatio float64) Budget {
	d := now.Add(scene)
	if !caller.IsZero() {
		if c := caller.Add(-skew); c.Before(d) {
			d = c
		}
	}
	return Budget{Deadline: d, MaxReserveRatio: maxReserveRatio}
}

// Remaining is the time left before the deadline (never negative).
func (b Budget) Remaining(now time.Time) time.Duration {
	if r := b.Deadline.Sub(now); r > 0 {
		return r
	}
	return 0
}

// Reserve caps the time held back for later stages at MaxReserveRatio of the
// remaining budget, so short-budget requests are not starved by fixed reserves.
func (b Budget) Reserve(now time.Time, want time.Duration) time.Duration {
	limit := time.Duration(float64(b.Remaining(now)) * b.MaxReserveRatio)
	if want > limit {
		return limit
	}
	if want < 0 {
		return 0
	}
	return want
}

// StageDeadline is the latest time this stage may use.
func (b Budget) StageDeadline(now time.Time, reserveForLater time.Duration) time.Time {
	return b.Deadline.Add(-b.Reserve(now, reserveForLater))
}

// AttemptDeadline caps one attempt by the stage window and its own timeout.
func AttemptDeadline(now, stageDeadline time.Time, timeout time.Duration) time.Time {
	if timeout > 0 {
		if t := now.Add(timeout); t.Before(stageDeadline) {
			return t
		}
	}
	return stageDeadline
}

// CanStart reports whether at least minStart remains before limit.
func CanStart(now, limit time.Time, minStart time.Duration) bool {
	return limit.Sub(now) >= minStart
}
