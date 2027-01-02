// Package executor runs an attempt plan: stage by stage, candidate by
// candidate, inside one absolute deadline, applying the unified outcome table,
// replay policy, candidate fallback rules, key rotation, same-target retry and
// fault-domain exclusion. Every hop is recorded in the attempt trace.
package executor

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/breaker"
	"github.com/ZevZev-AI/zevroute/internal/budget"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/ctxcache"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/preprocess"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/schema"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	"github.com/ZevZev-AI/zevroute/internal/usage"
)

// Executor holds the long-lived collaborators.
type Executor struct {
	Client   *dialect.Client
	Breakers *breaker.Registry
	Keys     *credential.Pools
	// KeyGuard disables keys that keep failing authentication (nil: off).
	KeyGuard *credential.Guard
	State    state.Store
	Metrics  *telemetry.Metrics
	Now      func() time.Time
	// Switches returns the operational switches in force (nil: none).
	Switches func() planner.Switches
	// Cache is the context cache (nil: off).
	Cache *ctxcache.Manager
	// Preprocess runs target preprocessors (nil: targets that need one
	// are skipped).
	Preprocess *preprocess.Registry
	// Schemas caches compiled output schemas (nil: a shared default).
	Schemas *schema.Cache
	// Usage receives one event per upstream attempt (nil: none).
	Usage UsageSink

	hedgeMu sync.Mutex
	hedges  map[string]*hedgeShare
}

// UsageSink receives usage events; it must not block.
type UsageSink interface{ Emit(usage.Event) }

// Input is one request to execute.
type Input struct {
	Plan     *planner.Plan
	Req      *request.Request
	Snapshot *config.Snapshot
	Budget   budget.Budget
}

// Output describes how the request ended when the executor did not already
// write a successful response.
type Output struct {
	Committed bool
	Class     outcome.Class
	Status    int
	Code      string
	Retryable bool
	// RetryAfter, when set, is when a target that was only overloaded may
	// have room again.
	RetryAfter time.Duration
	Static     *config.Exhausted
	Layer      int
	Attempts   []telemetry.Attempt
}

// LayerName renders the highest fallback layer used.
func LayerName(l int) string {
	if l == 0 {
		return "none"
	}
	return "L" + strconv.Itoa(l)
}

type run struct {
	// mu guards out.Attempts, out.Layer and cacheResends while a hedged
	// stage runs two attempts at once.
	mu        sync.Mutex
	prepMu    sync.Mutex
	e         *Executor
	in        Input
	w         http.ResponseWriter
	out       Output
	scene     string
	submitted bool
	// unsure is set once an upstream may have worked on the request.
	unsure bool
	// busy is the shortest time until a target that was only overloaded may
	// be tried again, 0 when there is none.
	busy time.Duration
	// cacheResends counts attempt records that were context cache misses
	// resent to the same target (not fallbacks).
	cacheResends int
	// stage is the stage the request is in (for zevroute_stage_total).
	stage string
	// start is when execution began (attempt offsets are relative to it).
	start time.Time
	// prep holds this request's preprocessing results.
	prep *preprocess.Cache
	// output is the request's output schema check; outputSkip, when set,
	// is recorded on successful attempts instead (streams, schemas the
	// gateway cannot compile).
	output     *dialect.OutputCheck
	outputSkip *schema.Report
	// halted is set when an attempt ended the request before sending.
	halted bool
}

// noteBusy records that a target could not be used because it is overloaded.
func (r *run) noteBusy(wait time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if wait = max(wait, time.Second); r.busy == 0 || wait < r.busy {
		r.busy = wait
	}
}

// noteOpen does so when an overload opened the breaker of t.
func (r *run) noteOpen(t *config.CTarget, now time.Time) {
	if wait, ok := r.e.Breakers.Get(t.BreakerKey(r.scene), t.Provider.Breaker).Busy(now); ok {
		r.noteBusy(wait)
	}
}

// enterStage records that the request left its current stage for name.
func (r *run) enterStage(name string) {
	if r.stage != "" && r.e.Metrics != nil {
		r.e.Metrics.Stages.WithLabelValues(r.scene, r.stage, "next").Inc()
	}
	r.stage = name
}

// leaveStage records how the request ended in its last stage: served by
// it, or ended there (failed, terminal, budget, static answer).
func (r *run) leaveStage() {
	if r.stage == "" || r.e.Metrics == nil {
		return
	}
	res := "ended"
	if r.out.Committed && r.out.Class == outcome.OK {
		res = "served"
	}
	r.e.Metrics.Stages.WithLabelValues(r.scene, r.stage, res).Inc()
}

func (r *run) layer(l int) {
	if l > r.out.Layer {
		r.out.Layer = l
	}
}

func (r *run) skip(stage, target, reason string) {
	r.record(telemetry.Attempt{Stage: stage, Target: target, Outcome: string(outcome.Skipped), Reason: reason,
		StartMS: r.e.Now().Sub(r.start).Milliseconds()})
	if r.e.Metrics != nil {
		r.e.Metrics.Skips.WithLabelValues(r.scene, target, reason).Inc()
	}
	r.mu.Lock()
	r.layer(2)
	r.mu.Unlock()
}

// skipRest records the untried targets of order as skipped for reason.
func (r *run) skipRest(stage string, order []planner.Attempt, tried map[string]bool, reason string) {
	seen := map[string]bool{}
	for _, a := range order {
		if n := a.Target.Name; !tried[n] && !seen[n] {
			seen[n] = true
			r.skip(stage, n, reason)
		}
	}
}

func (r *run) record(a telemetry.Attempt) {
	r.mu.Lock()
	r.out.Attempts = append(r.out.Attempts, a)
	r.mu.Unlock()
}

// HealthView adapts the breaker registry to the planner.
type HealthView struct{ Breakers *breaker.Registry }

// Allowed implements planner.Health.
func (h HealthView) Allowed(t *config.CTarget, scene string, now time.Time) bool {
	return h.Breakers.Get(t.BreakerKey(scene), t.Provider.Breaker).Allowed(now)
}

// Factor implements planner.Health.
func (h HealthView) Factor(t *config.CTarget, scene string, now time.Time) float64 {
	return h.Breakers.Get(t.BreakerKey(scene), t.Provider.Breaker).Factor(now)
}

// Execute runs the plan. On success the response has already been written
// and Output.Committed is true.
func (e *Executor) Execute(ctx context.Context, in Input, w http.ResponseWriter) Output {
	r := &run{e: e, in: in, w: w, scene: in.Plan.Scene.Name, start: e.Now()}
	r.out.Class = outcome.Skipped
	r.output, r.outputSkip = e.outputCheck(in)
	// Every attempt (hedges included) has returned by now: spooled media
	// can go.
	defer func() { r.prep.Close() }()
	r.execute(ctx)
	return r.out
}

// outputCheck prepares the scene's output schema check for the request.
func (e *Executor) outputCheck(in Input) (*dialect.OutputCheck, *schema.Report) {
	sc := in.Plan.Scene
	return dialect.NewOutputCheck(sc.SchemaMode, sc.SchemaMaxErrors, in.Req, e.Schemas)
}

func (r *run) execute(ctx context.Context) {
	plan := r.in.Plan
	b := r.in.Budget
	tried := map[string]bool{}
	badDomains := map[string]bool{}
	last := outcome.Class("")
	// lastElapsed is how long the attempt that produced last took.
	var lastElapsed time.Duration
	peerHops := 0
	maxHops := -1
	if h := plan.Scene.Spec.MaxPeerHops; h != nil {
		maxHops = *h
	}
	prevStage := ""
	escalated := false
	budgetOut := false
	defer r.leaveStage()

	for si, ps := range plan.Stages {
		st := ps.Stage
		if si > 0 && last != "" && !st.EnterOn[last] {
			r.finish(last, "")
			return
		}
		if si > 0 && last != "" {
			// elapsed conditions: a request that misses them passes this
			// stage by for the next one.
			reason := ""
			switch {
			case st.EnterBelow > 0 && lastElapsed >= st.EnterBelow:
				reason = "elapsed_exceeded"
			case st.EnterAtLeast > 0 && lastElapsed < st.EnterAtLeast:
				reason = "elapsed_below"
			}
			if reason != "" {
				r.skipRest(st.Spec.Name, ps.Order, tried, reason)
				continue
			}
		}
		if prevStage != "" && r.e.Metrics != nil {
			r.e.Metrics.Fallbacks.WithLabelValues(r.scene, prevStage, st.Spec.Name).Inc()
		}
		for _, s := range ps.Skipped {
			r.skip(st.Spec.Name, s.Target, s.Reason)
			if s.Reason == "breaker_open" {
				r.noteOpen(r.in.Snapshot.Targets[s.Target], r.e.Now())
			}
		}
		if ps.SkipAll {
			continue
		}
		r.enterStage(st.Spec.Name)
		var reserve time.Duration
		for _, later := range plan.Stages[si+1:] {
			if !later.SkipAll && len(later.Order) > 0 {
				reserve += later.Stage.Guarantee
			}
		}
		stageDeadline := b.StageDeadline(r.e.Now(), reserve)
		requests := 0
		stageAttempted := false

	candidates:
		for ai, a := range ps.Order {
			if requests >= st.MaxAttempts {
				break
			}
			t := a.Target
			if tried[t.Name] {
				continue
			}
			if badDomains[t.Provider.FaultDomain] {
				r.skip(st.Spec.Name, t.Name, "fault_domain_degraded")
				continue
			}
			if stageAttempted {
				if maxHops >= 0 && peerHops >= maxHops {
					r.skipRest(st.Spec.Name, ps.Order[ai:], tried, "peer_hops_exceeded")
					break candidates
				}
				peerHops++
				r.layer(4)
			}
			if st.Pick == "hedged" && !stageAttempted && requests+2 <= st.MaxAttempts {
				if partner, ok := hedgePartner(ps.Order[ai+1:], tried, badDomains); ok {
					now := r.e.Now()
					limit := attemptLimit(b, a, stageDeadline, now)
					if !budget.CanStart(now, limit, st.MinStart) {
						if !budget.CanStart(now, b.Deadline, st.MinStart) {
							budgetOut = true
						}
						r.skip(st.Spec.Name, t.Name, "budget")
						break candidates
					}
					hs := r.hedge(ctx, st, a, partner, limit)
					if r.halted {
						return
					}
					for _, h := range hs {
						if !h.sent {
							continue
						}
						tried[h.a.Target.Name] = true
						stageAttempted = true
						requests++
						if h.res.Detail == detailHedgeLost {
							// The other attempt answered: not a failure of this one.
							continue
						}
						last, lastElapsed = h.res.Class, h.res.Elapsed
						if r.settle(h.a, h.key, h.res, escalated) {
							return
						}
						if h.res.Class == outcome.Overloaded || h.res.Class == outcome.Unavailable {
							badDomains[h.a.Target.Provider.FaultDomain] = true
						}
					}
					continue
				}
			}
			excludeKeys := map[string]bool{}
			perTarget, keySwitches := 0, 0
			for {
				now := r.e.Now()
				limit := attemptLimit(b, a, stageDeadline, now)
				if !budget.CanStart(now, limit, st.MinStart) {
					if !budget.CanStart(now, b.Deadline, st.MinStart) {
						budgetOut = true
					}
					r.skip(st.Spec.Name, t.Name, "budget")
					break candidates
				}
				res, key, sent := r.attempt(ctx, st, a, now, limit, excludeKeys, r.w, false)
				if r.halted {
					return
				}
				if !sent {
					break // skipped before sending; reason already recorded
				}
				tried[t.Name] = true
				stageAttempted = true
				requests++
				perTarget++
				last, lastElapsed = res.Class, res.Elapsed
				if r.settle(a, key, res, escalated) {
					return
				}
				// L3: another key of the same provider for key-level rejections.
				if (res.Class == outcome.Overloaded || res.Class == outcome.UpstreamAuth) && key.Alias != "" && keySwitches < 2 {
					excludeKeys[key.Alias] = true
					if r.e.Keys.Available(t.Provider, excludeKeys, r.e.Now()) {
						keySwitches++
						r.layer(3)
						continue
					}
				}
				// L3: bounded same-target retry.
				if perTarget < st.MaxAttemptsPerTarget && st.RetryOn[res.Class] && requests < st.MaxAttempts {
					wait := time.Duration(perTarget) * 200 * time.Millisecond
					if wait > time.Second {
						wait = time.Second
					}
					if budget.CanStart(r.e.Now().Add(wait), limit, st.MinStart) {
						select {
						case <-ctx.Done():
							r.finish(outcome.Cancelled, "")
							return
						case <-time.After(wait):
						}
						r.layer(3)
						continue
					}
				}
				if res.Class == outcome.Overloaded || res.Class == outcome.Unavailable {
					badDomains[t.Provider.FaultDomain] = true
				}
				if f := a.Fallback; f != nil && f.MaxElapsedMS != nil && res.Elapsed > time.Duration(*f.MaxElapsedMS)*time.Millisecond {
					// A slow failure does not move on to a peer.
					r.skipRest(st.Spec.Name, ps.Order[ai+1:], tried, "elapsed_exceeded")
					break candidates
				}
				break
			}
		}
		if !stageAttempted && last == "" {
			last = outcome.Skipped
		}
		if stageAttempted || len(ps.Skipped) > 0 {
			prevStage = st.Spec.Name
			escalated = true
		}
		if budgetOut {
			break
		}
	}

	if budgetOut {
		r.finish(outcome.Timeout, "deadline_exceeded")
		return
	}
	if plan.OnExhausted != nil && plan.OnExhausted.Action == "static" {
		r.out.Static = plan.OnExhausted
		r.out.Class = outcome.OK
		r.out.Code = "exhausted_static"
		r.layer(6)
		return
	}
	if last == "" || last == outcome.Skipped {
		r.finish(outcome.Skipped, "routes_exhausted")
		return
	}
	r.finish(last, "")
}

// attemptLimit is the latest time an attempt on a may run until: the stage
// deadline, or what a candidate-level reserve leaves.
func attemptLimit(b budget.Budget, a planner.Attempt, stageDeadline, now time.Time) time.Time {
	if a.Fallback != nil && a.Fallback.ReserveMS != nil {
		return b.Deadline.Add(-b.Reserve(now, time.Duration(*a.Fallback.ReserveMS)*time.Millisecond))
	}
	return stageDeadline
}

// settle applies one sent attempt's result: it ends the request (true) on
// success, a committed response, cancellation, a terminal outcome or a
// result that may not be replayed, and otherwise cools keys so the caller
// can fall back.
func (r *run) settle(a planner.Attempt, key credential.Key, res dialect.Result, escalated bool) bool {
	plan, t := r.in.Plan, a.Target
	switch outcome.SubmissionOf(res.Class) {
	case outcome.NotSubmitted:
	case outcome.Rejected:
		r.submitted = true
	default:
		r.submitted, r.unsure = true, true
	}
	switch {
	case res.Class == outcome.OK:
		r.e.KeyGuard.Observe(t.Provider, key.Alias, res.Class, 0)
		r.out.Committed, r.out.Class = true, outcome.OK
		if escalated {
			r.layer(5)
		}
		return true
	case res.Committed:
		r.out.Committed, r.out.Class = true, res.Class
		return true
	case res.Class == outcome.Cancelled:
		r.finish(res.Class, "")
		return true
	case res.Class == outcome.ContentFiltered && plan.Scene.Spec.OnContentFilter != "next":
		r.finish(res.Class, "content_filtered")
		return true
	case res.Class == outcome.RequestInvalid && res.Detail != "context_length":
		r.finish(res.Class, "upstream_rejected_request")
		return true
	}

	var cool time.Duration
	if res.KeyCooldown > 0 {
		cool = res.KeyCooldown
	} else if res.Class == outcome.Overloaded || res.Class == outcome.UpstreamAuth {
		cool = res.RetryAfter
		if cool <= 0 || cool > time.Minute {
			cool = 5 * time.Second
			if res.Class == outcome.UpstreamAuth {
				cool = time.Minute
			}
		}
	}
	if res.Class == outcome.Overloaded {
		r.noteBusy(cool)
		r.e.Keys.CoolOverloaded(t.Provider, key.Alias, cool, r.e.Now())
	} else {
		r.e.Keys.Cool(t.Provider, key.Alias, cool, r.e.Now())
	}
	r.e.KeyGuard.Observe(t.Provider, key.Alias, res.Class, cool)

	eff := outcome.Effective(plan.Replay, t.Provider.Semantics)
	if !outcome.MayReplay(res.Class, eff) {
		r.finish(res.Class, "upstream_outcome_unknown")
		return true
	}
	if !fallbackAllows(a.Fallback, res) {
		r.finish(res.Class, "")
		return true
	}
	return false
}

// preprocess prepares the request for t. ok is false when the target must
// be skipped; with on_failure: original_refs a failure sends the request
// unchanged.
// errOriginalRefs: the original_refs fallback is not allowed for the
// request's references (original_refs_hosts).
var errOriginalRefs = errors.New("original references not allowed")

func (r *run) preprocess(ctx context.Context, t *config.CTarget, limit time.Time) (*request.Request, error) {
	if r.e.Preprocess == nil {
		return nil, errors.New("no preprocessor")
	}
	r.prepMu.Lock()
	defer r.prepMu.Unlock()
	if r.prep == nil {
		r.prep = &preprocess.Cache{}
	}
	pctx, cancel := context.WithTimeout(ctx, t.Preprocess.Timeout)
	defer cancel()
	if !limit.IsZero() {
		var c2 context.CancelFunc
		pctx, c2 = context.WithDeadline(pctx, limit)
		defer c2()
	}
	req, err := r.e.Preprocess.Run(pctx, t, r.in.Req, r.prep)
	if err == nil || errors.Is(err, preprocess.ErrMediaTooLarge) {
		return req, err
	}
	if t.Preprocess.OnFailure == config.OnFailureOriginal && ctx.Err() == nil {
		if !preprocess.OriginalRefsAllowed(r.in.Req, t.Preprocess.OriginalHosts) {
			return nil, errOriginalRefs
		}
		return r.in.Req, nil
	}
	return nil, err
}

// attempt sends one request. sent is false when the target was skipped
// before anything reached the network (the skip is recorded).
//
// w is where a response goes: the caller's writer, or a hedge gate.
func (r *run) attempt(ctx context.Context, st *config.CStage, a planner.Attempt, now, limit time.Time, excludeKeys map[string]bool, w http.ResponseWriter, hedge bool) (dialect.Result, credential.Key, bool) {
	t := a.Target
	stage := st.Spec.Name
	// Second checkpoint: a switch opened while the request waited still
	// stops it before anything is submitted.
	if r.e.Switches != nil {
		if sw := r.e.Switches(); sw != nil && sw.Disabled(r.scene, t, now) != "" {
			r.skip(stage, t.Name, "switch_disabled")
			return dialect.Result{}, credential.Key{}, false
		}
	}
	permit, ok := r.e.Breakers.Get(t.BreakerKey(r.scene), t.Provider.Breaker).Acquire(now)
	if !ok {
		r.skip(stage, t.Name, "breaker_open")
		r.noteOpen(t, now)
		return dialect.Result{}, credential.Key{}, false
	}
	releaseSlot := func() {}
	if max := t.Provider.Spec.Limits.MaxConcurrency; max > 0 {
		rel, ok := r.e.State.AcquireConcurrency("provider:"+t.Provider.Name, max)
		if !ok {
			permit.Done(now, outcome.Skipped)
			r.skip(stage, t.Name, "concurrency_full")
			r.noteBusy(time.Second)
			return dialect.Result{}, credential.Key{}, false
		}
		releaseSlot = rel
	}
	defer releaseSlot()
	releaseQuota := func() {}
	if q := t.Provider.Spec.Limits.WindowQuota; q != nil {
		qkey := "provider:" + t.Provider.Name
		if q.Scope == "provider_scene" {
			qkey += ":scene:" + r.scene
		}
		rel, ok, err := r.e.State.ReserveWindow(qkey, q.Requests, time.Duration(q.WindowMS)*time.Millisecond, now)
		if err != nil || !ok {
			permit.Done(now, outcome.Skipped)
			reason := "quota_exhausted"
			if err != nil {
				reason = "quota_unavailable"
			}
			r.skip(stage, t.Name, reason)
			return dialect.Result{}, credential.Key{}, false
		}
		releaseQuota = rel
	}
	req := r.in.Req
	if t.Preprocess != nil {
		var err error
		if req, err = r.preprocess(ctx, t, limit); err != nil {
			releaseQuota()
			permit.Done(now, outcome.Skipped)
			if errors.Is(err, preprocess.ErrMediaTooLarge) {
				// Over the media limits for any target: the request ends.
				r.skip(stage, t.Name, "media_too_large")
				r.mu.Lock() // the two attempts of a hedge may both get here
				if !r.halted {
					r.halted = true
					r.finish(outcome.RequestInvalid, "media_too_large")
				}
				r.mu.Unlock()
				return dialect.Result{}, credential.Key{}, false
			}
			reason := "preprocess_failed"
			if errors.Is(err, errOriginalRefs) {
				reason = "original_refs_refused"
			}
			r.skip(stage, t.Name, reason)
			return dialect.Result{}, credential.Key{}, false
		}
		// The attempt timeout starts once the request is ready to send.
		now = r.e.Now()
	}
	key, err := r.e.Keys.Pick(t.Provider, excludeKeys, now)
	if err != nil {
		releaseQuota()
		permit.Done(now, outcome.Skipped)
		r.skip(stage, t.Name, "no_credential")
		if wait, ok := r.e.Keys.Busy(t.Provider, now); ok {
			r.noteBusy(wait)
		}
		return dialect.Result{}, credential.Key{}, false
	}

	deadline := budget.AttemptDeadline(now, limit, st.AttemptTimeout)
	actx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	call := dialect.Call{
		Target:       t,
		Key:          key,
		Req:          req,
		JSONRequired: r.in.Plan.Scene.Spec.Contract.JSONOutput,
		Prompt:       r.in.Plan.Scene.Prompts[t.Name],
		TTFT:         st.TTFTTimeout,
		Output:       r.output,
		Integrity:    r.in.Plan.Scene.Integrity,
		Priority:     r.in.Plan.Priority,
		Commit: func(h http.Header) {
			r.mu.Lock()
			n, resends := len(r.out.Attempts), r.cacheResends
			r.mu.Unlock()
			h.Set("X-ZR-Target", t.Name)
			h.Set("X-ZR-Stage", stage)
			h.Set("X-ZR-Attempts", strconv.Itoa(n+1))
			fallback := "0"
			if n-resends > 0 || hedge {
				fallback = "1"
			}
			h.Set("X-ZR-Fallback", fallback)
			h.Set("X-ZR-Release", r.in.Snapshot.Release)
			if p := r.in.Plan.Priority; p != "" {
				h.Set("X-ZR-Priority-Effective", p)
			}
			if v := r.in.Plan.Variant; v != "" {
				h.Set("X-ZR-Variant", v)
			}
		},
	}
	if r.in.Plan.Scene.LogicalModel {
		call.ResponseModel = req.Features.Model
	}
	var cacheHandle ctxcache.Handle
	if r.e.Cache != nil {
		call.Cache, cacheHandle = r.e.Cache.Use(ctx, r.in.Plan.Scene, call)
	}
	res := r.e.Client.Do(ctx, actx, call, w)
	if res.Detail == dialect.DetailCacheMiss {
		// The upstream rejected the cache reference without generating:
		// the one case where the same target gets the request again
		// (design §8.2), with the full prompt.
		r.e.Cache.Invalidate(ctx, t.Name, cacheHandle)
		r.mu.Lock()
		r.out.Attempts = append(r.out.Attempts, telemetry.Attempt{Stage: stage, Target: t.Name, Key: key.Alias, StartMS: now.Sub(r.start).Milliseconds(),
			Outcome: string(res.Class), Reason: res.Detail, Status: res.Status, MS: r.e.Now().Sub(now).Milliseconds(), Hedge: hedge})
		r.cacheResends++
		r.mu.Unlock()
		call.Cache = nil
		res = r.e.Client.Do(ctx, actx, call, w)
	}
	if hw, ok := w.(*hedgeWriter); ok && hw.lost() {
		// The other attempt of the hedge answered first; this one was
		// cancelled (or its answer discarded) and is not a failure.
		res = dialect.Result{Class: outcome.Cancelled, Detail: detailHedgeLost, Status: res.Status, TTFT: res.TTFT, Usage: res.Usage, UpstreamID: res.UpstreamID,
			Tier: res.Tier, TrafficType: res.TrafficType}
	}
	end := r.e.Now()
	res.Elapsed = end.Sub(now)
	if outcome.SubmissionOf(res.Class) == outcome.NotSubmitted {
		releaseQuota()
	}
	permit.Done(end, res.Class)

	att := telemetry.Attempt{
		Stage: stage, Target: t.Name, Key: key.Alias, Outcome: string(res.Class), Reason: res.Detail, StartMS: now.Sub(r.start).Milliseconds(),
		Status: res.Status, MS: end.Sub(now).Milliseconds(), TTFTMS: res.TTFT.Milliseconds(), Probe: permit.Probe(), UpstreamID: res.UpstreamID,
		Hedge: hedge, Schema: res.Schema, Integrity: res.Integrity, Error: res.Error, Tier: res.Tier, TrafficType: res.TrafficType,
	}
	if u := res.Usage; !u.IsZero() {
		att.Tokens = &telemetry.Tokens{In: u.Input, Out: u.Output, CachedIn: u.CachedInput, CacheWrite: u.CacheWrite}
	}
	if att.Schema == nil && res.Class == outcome.OK && r.outputSkip != nil {
		att.Schema = r.outputSkip
	}
	if res.Class != outcome.OK && !res.Committed && outcome.SubmissionOf(res.Class) == outcome.Unknown {
		att.AbandonedAfterSubmit = true
	}
	r.record(att)
	if m := r.e.Metrics; m != nil {
		m.Attempts.WithLabelValues(r.scene, stage, t.Name, string(res.Class)).Inc()
		m.AttemptDur.WithLabelValues(t.Name, string(res.Class)).Observe(end.Sub(now).Seconds())
		if res.TTFT > 0 {
			m.TTFT.WithLabelValues(r.scene, t.Name).Observe(res.TTFT.Seconds())
		}
		if att.Schema != nil {
			m.OutputSchema.WithLabelValues(r.scene, t.Name, att.Schema.Result).Inc()
		}
		if res.Usage.Input > 0 {
			m.Tokens.WithLabelValues(r.scene, t.Name, "input").Add(float64(res.Usage.Input))
		}
		if res.Usage.Output > 0 {
			m.Tokens.WithLabelValues(r.scene, t.Name, "output").Add(float64(res.Usage.Output))
		}
		if res.Usage.CachedInput > 0 {
			m.Tokens.WithLabelValues(r.scene, t.Name, "cached_input").Add(float64(res.Usage.CachedInput))
		}
		if res.Usage.CacheWrite > 0 {
			m.Tokens.WithLabelValues(r.scene, t.Name, "cache_write").Add(float64(res.Usage.CacheWrite))
		}
		if res.Integrity != "" {
			m.Integrity.WithLabelValues(r.scene, t.Name, res.Integrity, strconv.FormatBool(res.Committed)).Inc()
		}
	}
	if r.e.Usage != nil {
		f := r.in.Req.Features
		ev := usage.Event{
			Time: now, RequestID: f.RequestID, Scene: r.scene, Caller: f.Caller, Stage: stage, Target: t.Name,
			Provider: t.Provider.Name, Model: t.Model, Key: key.Alias, UpstreamID: res.UpstreamID, Outcome: string(res.Class),
			Reason: res.Detail, Status: res.Status, Stream: f.Stream, Hedge: hedge, Delivered: res.Committed,
			MS: end.Sub(now).Milliseconds(), Integrity: res.Integrity,
		}
		if att.Tokens != nil {
			ev.Tokens = *att.Tokens
		}
		r.e.Usage.Emit(ev)
	}
	return res, key, true
}

func (r *run) finish(c outcome.Class, code string) {
	r.out.Class = c
	r.out.Status = outcome.HTTPStatus(c)
	if code == "" {
		code = "upstream_" + string(c)
	}
	switch code {
	case "routes_exhausted":
		r.out.Status = http.StatusServiceUnavailable
	case "deadline_exceeded":
		r.out.Status = http.StatusGatewayTimeout
	case "upstream_outcome_unknown":
		r.out.Status = http.StatusBadGateway
	case "media_too_large":
		r.out.Status = http.StatusRequestEntityTooLarge
	}
	r.out.Code = code
	r.out.Retryable = !r.submitted && c != outcome.Cancelled && code != "media_too_large"
	// Nothing was generated and a target will have room again: the caller
	// may send the request again, but not at once.
	if r.busy > 0 && !r.unsure && (c == outcome.Overloaded || code == "routes_exhausted") {
		r.out.Status, r.out.Retryable, r.out.RetryAfter = http.StatusTooManyRequests, true, r.busy
	}
}

func fallbackAllows(f *config.CandidateFallback, res dialect.Result) bool {
	if f == nil {
		return true
	}
	switch {
	case res.Class == outcome.Timeout:
		if f.OnTimeout != nil {
			return *f.OnTimeout
		}
	case res.Status >= 400:
		if f.HTTPStatus != nil {
			for _, s := range *f.HTTPStatus {
				if s == res.Status {
					return true
				}
			}
			return false
		}
	default:
		if f.OnOther != nil {
			return *f.OnOther
		}
	}
	return true
}
