// Package planner turns (snapshot, scene, request features, health, time)
// into an ordered attempt plan. It is a pure function apart from the health
// lookup, so the console simulator and tests run the exact production logic.
package planner

import (
	"crypto/sha256"
	"encoding/binary"
	"path"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// Health answers whether a target may currently be planned.
type Health interface {
	Allowed(target *config.CTarget, now time.Time) bool
}

// Skip explains why a candidate was removed before sending.
type Skip struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

// Attempt is one planned candidate.
type Attempt struct {
	Target   *config.CTarget
	Fallback *config.CandidateFallback
}

// Stage is a planned stage.
type Stage struct {
	Stage    *config.CStage
	Order    []Attempt
	Skipped  []Skip
	SkipAll  bool   // lane default "skip": no attempt in this stage
	SkipNote string // why the stage has no attempts
}

// Plan is the full attempt plan for one request.
type Plan struct {
	Scene       *config.CScene
	Rule        string
	Budget      time.Duration
	Priority    string
	Replay      outcome.Replay
	OnExhausted *config.Exhausted
	Stages      []Stage
}

// Build constructs the plan.
func Build(scene *config.CScene, f request.Features, health Health, now time.Time) *Plan {
	p := &Plan{Scene: scene, Budget: scene.Budget, Priority: scene.Priority, Replay: scene.Replay, OnExhausted: scene.OnExhausted}
	chain := scene.Chain
	for _, r := range scene.Rules {
		if !matches(r.Spec.Match, f) {
			continue
		}
		p.Rule = r.Spec.Name
		if r.Chain != nil {
			chain = r.Chain
		}
		if o := r.Spec.Override; o != nil {
			if o.BudgetMS > 0 {
				p.Budget = time.Duration(o.BudgetMS) * time.Millisecond
			}
			if o.Priority != "" {
				p.Priority = o.Priority
			}
			if o.Replay != "" {
				p.Replay = outcome.Replay(o.Replay)
			}
			if o.OnExhausted != nil {
				p.OnExhausted = o.OnExhausted
			}
		}
		break
	}
	for _, st := range chain {
		p.Stages = append(p.Stages, planStage(scene, st, f, health, now))
	}
	return p
}

func matches(m config.Match, f request.Features) bool {
	if len(m.Model) > 0 && !anyGlob(m.Model, f.Model) {
		return false
	}
	if len(m.Caller) > 0 && !contains(m.Caller, f.Caller) {
		return false
	}
	for _, mod := range m.Modalities {
		if !f.Modalities[mod] {
			return false
		}
	}
	if m.Stream != nil && *m.Stream != f.Stream {
		return false
	}
	for k, vals := range m.Native {
		v, ok := f.Native[k]
		if !ok || (len(vals) > 0 && !contains(vals, v)) {
			return false
		}
	}
	return true
}

func anyGlob(globs []string, s string) bool {
	for _, g := range globs {
		if ok, _ := path.Match(strings.ToLower(g), s); ok {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Eligible reports why a target cannot serve f ("" when eligible).
func Eligible(t *config.CTarget, f request.Features) string {
	for m := range f.Modalities {
		if !t.Modalities[m] {
			return "ineligible:" + m
		}
	}
	caps := t.Spec.Capabilities
	if f.JSON && !caps.JSON {
		return "ineligible:json"
	}
	if f.Tools && !caps.Tools {
		return "ineligible:tools"
	}
	if f.Stream && caps.NoStream {
		return "ineligible:stream"
	}
	for k, v := range f.Native {
		if !t.AllowsNative(k, v) {
			return "ineligible:native." + k
		}
	}
	return ""
}

func filter(t *config.CTarget, f request.Features, health Health, now time.Time) string {
	if reason := Eligible(t, f); reason != "" {
		return reason
	}
	if health != nil && !health.Allowed(t, now) {
		return "breaker_open"
	}
	return ""
}

func planStage(scene *config.CScene, st *config.CStage, f request.Features, health Health, now time.Time) Stage {
	out := Stage{Stage: st}
	hash := scene.Hash
	if st.Hash != nil {
		hash = *st.Hash
	}
	key := routingKey(scene, f)

	if st.Pick == "lane" {
		chosen := laneChoice(scene, st, hash, f, key)
		if chosen == nil {
			if st.DefaultSkip {
				out.SkipAll = true
				out.SkipNote = "lane_default_skip"
				return out
			}
			chosen = &config.CCandidate{Target: st.DefaultTarget, Weight: 0}
		}
		if reason := filter(chosen.Target, f, health, now); reason != "" {
			out.Skipped = append(out.Skipped, Skip{chosen.Target.Name, reason})
			// An unusable lane falls to the stage default, like an unlisted share.
			if st.DefaultTarget != nil && st.DefaultTarget != chosen.Target {
				if r2 := filter(st.DefaultTarget, f, health, now); r2 == "" {
					out.Order = append(out.Order, Attempt{Target: st.DefaultTarget})
				} else {
					out.Skipped = append(out.Skipped, Skip{st.DefaultTarget.Name, r2})
				}
			}
			if len(out.Order) == 0 {
				out.SkipNote = "no_eligible"
			}
			return out
		}
		out.Order = append(out.Order, Attempt{Target: chosen.Target, Fallback: chosen.Fallback})
		return out
	}

	var pool []config.CCandidate
	for _, c := range st.Candidates {
		if reason := filter(c.Target, f, health, now); reason != "" {
			out.Skipped = append(out.Skipped, Skip{c.Target.Name, reason})
			continue
		}
		pool = append(pool, c)
	}
	if st.DefaultTarget != nil {
		rest := modulus(hash) - sumWeights(st.Candidates)
		if reason := filter(st.DefaultTarget, f, health, now); reason != "" {
			out.Skipped = append(out.Skipped, Skip{st.DefaultTarget.Name, reason})
		} else if rest > 0 {
			merged := false
			for i := range pool {
				if pool[i].Target == st.DefaultTarget {
					pool[i].Weight += rest
					merged = true
				}
			}
			if !merged {
				pool = append(pool, config.CCandidate{Target: st.DefaultTarget, Weight: rest})
			}
		}
	}
	switch st.Pick {
	case "ordered":
	default:
		pool = weightedOrder(pool, scene, st, hash, f, key)
	}
	for _, c := range pool {
		out.Order = append(out.Order, Attempt{Target: c.Target, Fallback: c.Fallback})
	}
	if len(out.Order) == 0 {
		out.SkipNote = "no_eligible"
	}
	return out
}

func routingKey(scene *config.CScene, f request.Features) string {
	if scene.Spec.RoutingKey == "header" && f.RouteKey != "" {
		return f.RouteKey
	}
	return f.RequestID
}

func sumWeights(cs []config.CCandidate) int {
	n := 0
	for _, c := range cs {
		n += c.Weight
	}
	return n
}

func modulus(h config.Hash) int {
	if h.Mode == "compat" {
		return h.Modulus
	}
	return 100
}

// Bucket returns the bucket for purpose in [0, n).
func Bucket(h config.Hash, salt, purpose string, f request.Features, key string, n int) int {
	var input string
	if h.Mode == "compat" {
		input = expand(h.Input, f, key)
		n = h.Modulus
	} else {
		input = salt + ":" + purpose + ":" + key
	}
	sum := sha256.Sum256([]byte(input))
	return int(uint64(binary.BigEndian.Uint32(sum[:4])) % uint64(n))
}

func expand(tmpl string, f request.Features, key string) string {
	return strings.NewReplacer(
		"{caller}", f.Caller, "{scene}", f.Scene, "{model}", f.Model,
		"{request_id}", f.RequestID, "{route_key}", key,
	).Replace(tmpl)
}

func laneChoice(scene *config.CScene, st *config.CStage, h config.Hash, f request.Features, key string) *config.CCandidate {
	var bucket, scale int
	if h.Mode == "compat" {
		bucket = Bucket(h, "", "", f, key, h.Modulus)
		scale = 1
	} else {
		bucket = Bucket(h, scene.Spec.Salt, "lane:"+st.Spec.Name, f, key, 10000)
		scale = 100
	}
	cum := 0
	for i := range st.Candidates {
		cum += st.Candidates[i].Weight * scale
		if bucket < cum {
			return &st.Candidates[i]
		}
	}
	return nil
}

func weightedOrder(pool []config.CCandidate, scene *config.CScene, st *config.CStage, h config.Hash, f request.Features, key string) []config.CCandidate {
	if len(pool) <= 1 {
		return pool
	}
	remaining := append([]config.CCandidate(nil), pool...)
	out := make([]config.CCandidate, 0, len(pool))
	for pos := 0; len(remaining) > 0; pos++ {
		total := sumWeights(remaining)
		if total <= 0 {
			out = append(out, remaining...)
			break
		}
		var b int
		if h.Mode == "compat" && pos == 0 {
			// Compat mode reproduces the legacy first choice exactly: the
			// bucket indexes the declared cumulative percentages.
			b = Bucket(h, "", "", f, key, h.Modulus)
			if b >= total {
				b = total - 1
			}
		} else {
			b = Bucket(config.Hash{Mode: "zr_v1"}, scene.Spec.Salt, "order:"+st.Spec.Name+":"+itoa(pos), f, key, total)
		}
		for i, c := range remaining {
			b -= c.Weight
			if b < 0 {
				out = append(out, c)
				remaining = append(remaining[:i], remaining[i+1:]...)
				break
			}
		}
	}
	return out
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	n := len(buf)
	for i > 0 {
		n--
		buf[n] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[n:])
}
