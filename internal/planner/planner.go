// Package planner turns (snapshot, scene, request features, health, time)
// into an ordered attempt plan. It is a pure function apart from the health
// lookup, so the console simulator and tests run the exact production logic.
package planner

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// Health answers whether a target may currently be planned and which share
// of its weight an adaptive candidate keeps.
type Health interface {
	// scene is the scene being planned (breakers may be scoped to it).
	Allowed(target *config.CTarget, scene string, now time.Time) bool
	Factor(target *config.CTarget, scene string, now time.Time) float64
}

// Switches are the operational overrides in force (see internal/ops).
type Switches interface {
	// Disabled returns the id of a switch removing t from scene ("" if none).
	Disabled(scene string, t *config.CTarget, now time.Time) string
	// Paused returns the id of a switch pausing scene's stage.
	Paused(scene, stage string, now time.Time) string
	// Forced returns the target a switch forces scene onto.
	Forced(scene string, now time.Time) (target string, exclusive bool, id string)
	// Scale returns the weight factor for t in scene and the switches applied.
	Scale(scene string, t *config.CTarget, now time.Time) (float64, []string)
}

// Env is what the planner consults besides the scene and the request.
type Env struct {
	Health   Health
	Switches Switches
	// Targets resolves force_target switches.
	Targets map[string]*config.CTarget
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

// Spill is one spillover hop of a shed share.
type Spill struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Weight int    `json:"weight"`
	Hop    int    `json:"hop"`
}

// Stage is a planned stage.
type Stage struct {
	Stage   *config.CStage
	Order   []Attempt
	Skipped []Skip
	// Spills are the spillover hops of shares candidates gave up.
	Spills   []Spill
	SkipAll  bool   // lane default "skip": no attempt in this stage
	SkipNote string // why the stage has no attempts
}

// Plan is the full attempt plan for one request.
type Plan struct {
	Scene       *config.CScene
	Rule        string
	Variant     string
	Schedules   []string
	Budget      time.Duration
	Priority    string
	Replay      outcome.Replay
	OnExhausted *config.Exhausted
	Stages      []Stage
	// Switches lists the ids of operational switches that shaped the plan.
	Switches []string
}

func (p *Plan) noteSwitch(ids ...string) {
	for _, id := range ids {
		if id != "" && !contains(p.Switches, id) {
			p.Switches = append(p.Switches, id)
		}
	}
}

// env carries one Build call's inputs.
type env struct {
	scene  *config.CScene
	f      request.Features
	health Health
	sw     Switches
	now    time.Time
	plan   *Plan
}

func (e *env) filter(t *config.CTarget) string {
	if e.sw != nil {
		if id := e.sw.Disabled(e.scene.Name, t, e.now); id != "" {
			e.plan.noteSwitch(id)
			return "switch_disabled"
		}
	}
	if ok, rule := e.scene.Models.Allowed(e.f.Model, t); !ok {
		if rule == "unknown_model" {
			return "ineligible:unknown_model"
		}
		return "ineligible:model_rule"
	}
	return filter(t, e.scene.Name, e.f, e.health, e.now)
}

// Build constructs the plan without operational switches.
func Build(scene *config.CScene, f request.Features, health Health, now time.Time) *Plan {
	return BuildEnv(scene, f, Env{Health: health}, now)
}

// BuildEnv constructs the plan.
func BuildEnv(scene *config.CScene, f request.Features, en Env, now time.Time) *Plan {
	health := en.Health
	p := &Plan{Scene: scene, Budget: scene.Budget, Priority: scene.Priority, Replay: scene.Replay, OnExhausted: scene.OnExhausted}
	chain := scene.Chain
	ruleChain := false
	for _, r := range scene.Rules {
		if !matches(r.Spec.Match, f) {
			continue
		}
		p.Rule = r.Spec.Name
		if r.Chain != nil {
			chain, ruleChain = r.Chain, true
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
	// Variants split the default chain's traffic; a rule that picks its own
	// chain has already decided.
	if !ruleChain && len(scene.Variants) > 0 {
		b := Bucket(config.Hash{Mode: "zr_v1"}, scene.Spec.Salt, "variant", f, routingKey(scene, f), 10000)
		cum := 0
		for _, v := range scene.Variants {
			cum += v.BasisPoints
			if b < cum {
				chain, p.Variant = v.Chain, v.Name
				break
			}
		}
	}
	weights := map[string]map[string]int{}
	for _, sc := range scene.Schedules {
		if _, done := weights[sc.Stage]; done || !sc.Active(now) {
			continue
		}
		weights[sc.Stage] = sc.Weights
		p.Schedules = append(p.Schedules, sc.Name)
	}
	e := &env{scene: scene, f: f, health: health, sw: en.Switches, now: now, plan: p}
	if en.Switches != nil && len(chain) > 0 {
		if name, exclusive, id := en.Switches.Forced(scene.Name, now); name != "" {
			if t := en.Targets[name]; t != nil {
				p.noteSwitch(id)
				forced := *chain[0]
				forced.Spec.Name = "switch:force"
				forced.Pick = "ordered"
				forced.Candidates = []config.CCandidate{{Target: t, Weight: 1}}
				forced.DefaultTarget, forced.DefaultSkip, forced.Hash, forced.Guarantee = nil, false, nil, 0
				if exclusive {
					chain = []*config.CStage{&forced}
				} else {
					chain = append([]*config.CStage{&forced}, chain...)
				}
			}
		}
	}
	for _, st := range chain {
		p.Stages = append(p.Stages, e.planStage(st, weights[st.Spec.Name]))
	}
	return p
}

// candidates returns the stage candidates with schedule weights applied.
func candidates(st *config.CStage, override map[string]int) []config.CCandidate {
	if override == nil {
		return st.Candidates
	}
	out := append([]config.CCandidate(nil), st.Candidates...)
	for i := range out {
		if w, ok := override[out[i].Target.Name]; ok {
			out[i].Weight = w
		}
	}
	return out
}

// kept is the part of weight an adaptive candidate keeps at factor f. It
// rounds up so a recovering target always receives some traffic.
func kept(weight int, f float64) int {
	if f >= 1 {
		return weight
	}
	if f <= 0 {
		return 0
	}
	return int(math.Ceil(float64(weight) * f))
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
	if embed := f.Op == request.OpEmbeddings; embed != t.Spec.Capabilities.Embedding {
		if embed {
			return "ineligible:embeddings"
		}
		return "ineligible:chat"
	}
	for m := range f.Modalities {
		if !t.Modalities[m] {
			return "ineligible:" + m
		}
	}
	caps := t.Spec.Capabilities
	if f.JSON && !caps.JSON {
		return "ineligible:json"
	}
	// generic_json dialects never carry tools and stream only when they
	// declare stream positions.
	generic := t.Provider.Dialect != nil && t.Provider.Dialect.Family == config.FamilyGenericJSON
	if f.Tools && (!caps.Tools || generic) {
		return "ineligible:tools"
	}
	if f.Stream && (caps.NoStream || !t.Provider.Dialect.Streams()) {
		return "ineligible:stream"
	}
	for k, v := range f.Native {
		if !t.AllowsNative(k, v) {
			return "ineligible:native." + k
		}
	}
	return ""
}

func filter(t *config.CTarget, scene string, f request.Features, health Health, now time.Time) string {
	// Only enabled and canary providers take live traffic, even when a
	// stage lists them explicitly.
	if st := t.Provider.Status; st != "" && st != config.StatusEnabled && st != config.StatusCanary {
		return "provider_" + st
	}
	if reason := Eligible(t, f); reason != "" {
		return reason
	}
	if health != nil && !health.Allowed(t, scene, now) {
		return "breaker_open"
	}
	return ""
}

func (e *env) planStage(st *config.CStage, override map[string]int) Stage {
	scene, f, health, now := e.scene, e.f, e.health, e.now
	out := Stage{Stage: st}
	if e.sw != nil {
		if id := e.sw.Paused(scene.Name, st.Spec.Name, now); id != "" {
			e.plan.noteSwitch(id)
			out.SkipAll, out.SkipNote = true, "switch_paused"
			return out
		}
	}
	hash := scene.Hash
	if st.Hash != nil {
		hash = *st.Hash
	}
	key := routingKey(scene, f)
	cands := candidates(st, override)
	factor := func(t *config.CTarget) float64 {
		if health == nil {
			return 1
		}
		return health.Factor(t, scene.Name, now)
	}

	if st.Pick == "lane" {
		// toDefault sends the request where an unlisted share goes.
		toDefault := func() Stage {
			if st.DefaultSkip || st.DefaultTarget == nil {
				out.SkipAll = st.DefaultSkip
				out.SkipNote = "lane_default_skip"
				if !st.DefaultSkip {
					out.SkipNote = "no_eligible"
				}
				return out
			}
			if r := e.filter(st.DefaultTarget); r != "" {
				out.Skipped = append(out.Skipped, Skip{st.DefaultTarget.Name, r})
				out.SkipNote = "no_eligible"
				return out
			}
			out.Order = append(out.Order, Attempt{Target: st.DefaultTarget})
			return out
		}
		chosen, pos, scale := laneChoice(scene, st, hash, f, key, cands)
		if chosen == nil {
			return toDefault()
		}
		reason := e.filter(chosen.Target)
		shed := chosen.Adaptive && (reason == "breaker_open" ||
			(reason == "" && pos >= kept(chosen.Weight*scale, factor(chosen.Target))))
		if shed {
			if reason == "" {
				reason = "adaptive_share"
			}
			out.Skipped = append(out.Skipped, Skip{chosen.Target.Name, reason})
			// Lanes are positional: past the first hop the request follows
			// the chain only through spillover targets whose breaker is open.
			from := chosen.Target
			for hop, sp := 1, chosen.Spillover; sp != nil; hop++ {
				out.Spills = append(out.Spills, Spill{From: from.Name, To: sp.Name, Hop: hop})
				r := e.filter(sp)
				if r == "" {
					out.Order = append(out.Order, Attempt{Target: sp})
					return out
				}
				out.Skipped = append(out.Skipped, Skip{sp.Name, r})
				next := st.SpillNext(sp)
				if r != "breaker_open" || hop >= st.SpillDepth || next == nil {
					break
				}
				from, sp = sp, next.Spillover
			}
			return toDefault()
		}
		if reason != "" {
			out.Skipped = append(out.Skipped, Skip{chosen.Target.Name, reason})
			// An unusable lane falls to the stage default, like an unlisted share.
			if st.DefaultTarget != nil && st.DefaultTarget != chosen.Target {
				return toDefault()
			}
			out.SkipNote = "no_eligible"
			return out
		}
		out.Order = append(out.Order, Attempt{Target: chosen.Target, Fallback: chosen.Fallback})
		return out
	}

	var pool []config.CCandidate
	spill := map[*config.CTarget]int{}
	var spillOrder []*config.CTarget
	give := func(t *config.CTarget, w int) {
		if w <= 0 {
			return
		}
		if _, ok := spill[t]; !ok {
			spillOrder = append(spillOrder, t)
		}
		spill[t] += w
	}
	// spillTo sends w shed by from along its spillover chain: past the
	// first hop, an adaptive spillover target with a spillover of its own
	// keeps its health factor of the share and passes the rest on (all of
	// it while its breaker is open), up to the stage's depth.
	spillTo := func(from *config.CTarget, to *config.CTarget, w int) {
		for hop := 1; w > 0; hop++ {
			out.Spills = append(out.Spills, Spill{From: from.Name, To: to.Name, Weight: w, Hop: hop})
			next := st.SpillNext(to)
			if hop >= st.SpillDepth || next == nil {
				give(to, w)
				return
			}
			pass := 0
			switch e.filter(to) {
			case "breaker_open":
				pass = w
			case "":
				k := kept(w, factor(to))
				give(to, k)
				pass = w - k
			default:
				give(to, w) // unusable for another reason: dropped later
				return
			}
			from, to, w = to, next.Spillover, pass
		}
	}
	for _, c := range cands {
		if reason := e.filter(c.Target); reason != "" {
			out.Skipped = append(out.Skipped, Skip{c.Target.Name, reason})
			if c.Adaptive && c.Spillover != nil && reason == "breaker_open" {
				spillTo(c.Target, c.Spillover, c.Weight)
			}
			continue
		}
		if c.Adaptive {
			if k := kept(c.Weight, factor(c.Target)); k < c.Weight {
				if c.Spillover != nil {
					spillTo(c.Target, c.Spillover, c.Weight-k)
				}
				c.Weight = k
			}
		}
		if e.sw != nil && c.Weight > 0 {
			// Scaling never revives a candidate whose share is zero.
			if fs, ids := e.sw.Scale(scene.Name, c.Target, now); len(ids) > 0 {
				e.plan.noteSwitch(ids...)
				c.Weight = int(math.Max(1, math.Round(float64(c.Weight)*fs)))
			}
		}
		pool = append(pool, c)
	}
	if st.DefaultTarget != nil {
		if rest := modulus(hash) - sumWeights(cands); rest > 0 {
			give(st.DefaultTarget, rest)
		}
	}
	for _, t := range spillOrder {
		merged := false
		for i := range pool {
			if pool[i].Target == t {
				pool[i].Weight += spill[t]
				merged = true
			}
		}
		if merged {
			continue
		}
		if reason := e.filter(t); reason != "" {
			if !skipped(out.Skipped, t.Name) {
				out.Skipped = append(out.Skipped, Skip{t.Name, reason})
			}
			continue
		}
		pool = append(pool, config.CCandidate{Target: t, Weight: spill[t]})
	}
	// Higher-priority groups are tried first; within a group the stage's
	// pick applies.
	sort.SliceStable(pool, func(i, j int) bool { return pool[i].Priority > pool[j].Priority })
	if st.Pick != "ordered" {
		var ordered []config.CCandidate
		for i := 0; i < len(pool); {
			j := i
			for j < len(pool) && pool[j].Priority == pool[i].Priority {
				j++
			}
			ordered = append(ordered, weightedOrder(pool[i:j], scene, st, hash, f, key)...)
			i = j
		}
		pool = ordered
	}
	for _, c := range pool {
		out.Order = append(out.Order, Attempt{Target: c.Target, Fallback: c.Fallback})
	}
	if len(out.Order) == 0 {
		out.SkipNote = "no_eligible"
	}
	return out
}

func skipped(list []Skip, name string) bool {
	for _, s := range list {
		if s.Target == name {
			return true
		}
	}
	return false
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

// laneChoice returns the lane owning the request's bucket, the bucket's
// offset inside that lane and the scale of the offset (units per weight).
func laneChoice(scene *config.CScene, st *config.CStage, h config.Hash, f request.Features, key string, cands []config.CCandidate) (*config.CCandidate, int, int) {
	var bucket, scale int
	if h.Mode == "compat" {
		bucket = Bucket(h, "", "", f, key, h.Modulus)
		scale = 1
	} else {
		bucket = Bucket(h, scene.Spec.Salt, "lane:"+st.Spec.Name, f, key, 10000)
		scale = 100
	}
	cum := 0
	for i := range cands {
		w := cands[i].Weight * scale
		if bucket < cum+w {
			return &cands[i], bucket - cum, scale
		}
		cum += w
	}
	return nil, 0, scale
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
