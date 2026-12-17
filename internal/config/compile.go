package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// MaxDocumentBytes bounds a single release document.
const MaxDocumentBytes = 1 << 20

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@:-]{0,127}$`)

// Snapshot is the compiled, immutable routing table used on the request path.
type Snapshot struct {
	Release   string
	Revision  int64
	Source    string
	Raw       []byte
	Providers map[string]*CProvider
	Targets   map[string]*CTarget
	Scenes    map[string]*CScene
	Defaults  CDefaults
}

// CDefaults are resolved global defaults.
type CDefaults struct {
	MinStart        time.Duration
	MaxReserveRatio float64
	Breaker         BreakerConfig
}

// CProvider is a compiled provider.
type CProvider struct {
	Name        string
	Spec        Provider
	FaultDomain string
	Semantics   outcome.Semantics
	Breaker     BreakerConfig
}

// CTarget is a compiled target.
type CTarget struct {
	Name       string
	Provider   *CProvider
	Model      string
	Modalities map[string]bool
	Spec       Target
	native     map[string]map[string]bool
}

// AllowsNative reports whether the target accepts native parameter key=value.
func (t *CTarget) AllowsNative(key, value string) bool {
	values, ok := t.native[key]
	if !ok {
		return false
	}
	return len(values) == 0 || values[value]
}

// CScene is a compiled scene.
type CScene struct {
	Name        string
	Spec        Scene
	Replay      outcome.Replay
	Priority    string
	Budget      time.Duration
	Hash        Hash
	Callers     map[string]bool
	Modalities  map[string]bool
	Rules       []*CRule
	Chain       []*CStage
	OnExhausted *Exhausted
}

// CRule is a compiled scene rule.
type CRule struct {
	Spec  Rule
	Chain []*CStage // nil keeps the scene chain
}

// CStage is a compiled stage.
type CStage struct {
	Index                int
	Spec                 Stage
	Pick                 string
	Candidates           []CCandidate
	DefaultTarget        *CTarget
	DefaultSkip          bool
	Hash                 *Hash
	AttemptTimeout       time.Duration
	TTFTTimeout          time.Duration
	MinStart             time.Duration
	Guarantee            time.Duration
	MaxAttempts          int
	MaxAttemptsPerTarget int
	RetryOn              map[outcome.Class]bool
	EnterOn              map[outcome.Class]bool
}

// CCandidate is a compiled candidate.
type CCandidate struct {
	Target   *CTarget
	Weight   int
	Fallback *CandidateFallback
}

var defaultEnterOn = []outcome.Class{
	outcome.ConnectFailed, outcome.Overloaded, outcome.Unavailable, outcome.Timeout,
	outcome.Broken, outcome.InvalidOutput, outcome.UpstreamAuth, outcome.Skipped,
	outcome.ContentFiltered,
}

var defaultRetryOn = []outcome.Class{outcome.ConnectFailed, outcome.Overloaded}

// DefaultBreaker holds the breaker defaults from the design.
var DefaultBreaker = BreakerConfig{
	WindowMS: 30000, MinSamples: 20, OpenRatio: 0.5,
	FastTripCount: 3, FastTripMS: 10000,
	CooldownMS: 30000, MaxCooldownMS: 900000,
}

// Decode parses YAML or JSON strictly: unknown fields reject the document.
func Decode(data []byte) (*Document, error) {
	if len(data) > MaxDocumentBytes {
		return nil, fmt.Errorf("document exceeds %d bytes", MaxDocumentBytes)
	}
	jsonData, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(jsonData))
	dec.DisallowUnknownFields()
	var doc Document
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("decode: expected exactly one document")
	}
	return &doc, nil
}

// Load decodes and compiles a document.
func Load(data []byte, release string, revision int64, source string) (*Snapshot, error) {
	doc, err := Decode(data)
	if err != nil {
		return nil, err
	}
	snap, err := Compile(doc)
	if err != nil {
		return nil, err
	}
	snap.Release, snap.Revision, snap.Source, snap.Raw = release, revision, source, data
	return snap, nil
}

type errs struct{ list []string }

func (e *errs) add(format string, args ...any) { e.list = append(e.list, fmt.Sprintf(format, args...)) }
func (e *errs) err() error {
	if len(e.list) == 0 {
		return nil
	}
	sort.Strings(e.list)
	return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(e.list, "\n  - "))
}

func ms(v int) time.Duration { return time.Duration(v) * time.Millisecond }

func validDialect(d string) bool { return d == "openai" || d == "anthropic" || d == "gemini" }

var modalities = map[string]bool{"text": true, "image": true, "audio": true, "video": true, "file": true}

// Compile validates the whole graph and builds the snapshot.
func Compile(doc *Document) (*Snapshot, error) {
	var e errs
	if doc.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %d (this build supports %d)", doc.SchemaVersion, SchemaVersion)
	}
	snap := &Snapshot{Providers: map[string]*CProvider{}, Targets: map[string]*CTarget{}, Scenes: map[string]*CScene{}}

	d := doc.Defaults
	snap.Defaults.MinStart = ms(d.MinStartMS)
	if d.MinStartMS == 0 {
		snap.Defaults.MinStart = time.Second
	}
	snap.Defaults.MaxReserveRatio = d.MaxReserveRatio
	if d.MaxReserveRatio == 0 {
		snap.Defaults.MaxReserveRatio = 0.5
	}
	if d.MaxReserveRatio < 0 || d.MaxReserveRatio > 0.9 || d.MinStartMS < 0 {
		e.add("defaults: max_reserve_ratio must be in (0,0.9] and min_start_ms >= 0")
	}
	snap.Defaults.Breaker = mergeBreaker(DefaultBreaker, d.Breaker)

	if len(doc.Providers) == 0 || len(doc.Targets) == 0 || len(doc.Scenes) == 0 {
		e.add("providers, targets and scenes are all required")
	}

	for name, p := range doc.Providers {
		if !namePattern.MatchString(name) {
			e.add("provider %q: invalid name", name)
		}
		if !validDialect(p.Dialect) {
			e.add("provider %q: unsupported dialect %q", name, p.Dialect)
		}
		if u, err := url.Parse(p.BaseURL); err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
			e.add("provider %q: base_url must be http(s) without userinfo, query or fragment", name)
		}
		sem := outcome.Semantics(p.SubmitSemantics)
		if sem == "" {
			sem = outcome.Stateless
		}
		if sem != outcome.Stateless && sem != outcome.BilledOnce && sem != outcome.CreatesJob {
			e.add("provider %q: unknown submit_semantics %q", name, p.SubmitSemantics)
		}
		for i, c := range p.Credentials {
			if !strings.HasPrefix(c.Ref, "env://") && !strings.HasPrefix(c.Ref, "file://") {
				e.add("provider %q: credentials[%d] must be env:// or file://", name, i)
			}
			if c.Weight < 0 || c.Weight > 10000 {
				e.add("provider %q: credentials[%d] weight out of range", name, i)
			}
		}
		if q := p.Limits.WindowQuota; q != nil && (q.Requests < 1 || q.WindowMS < 1000) {
			e.add("provider %q: window_quota needs requests >= 1 and window_ms >= 1000", name)
		}
		if p.Limits.MaxConcurrency < 0 {
			e.add("provider %q: max_concurrency must be >= 0", name)
		}
		for h := range p.Headers {
			if isSensitiveHeader(h) {
				e.add("provider %q: header %q must come from credentials", name, h)
			}
		}
		fd := p.FaultDomain
		if fd == "" {
			fd = name
		}
		snap.Providers[name] = &CProvider{Name: name, Spec: p, FaultDomain: fd, Semantics: sem, Breaker: mergeBreaker(snap.Defaults.Breaker, p.Breaker)}
	}

	for name, t := range doc.Targets {
		if !namePattern.MatchString(name) {
			e.add("target %q: invalid name", name)
		}
		p := snap.Providers[t.Provider]
		if p == nil {
			e.add("target %q: unknown provider %q", name, t.Provider)
			continue
		}
		if t.Model == "" {
			e.add("target %q: model is required", name)
		}
		mods := map[string]bool{"text": true}
		for _, m := range t.Capabilities.Modalities {
			if !modalities[m] {
				e.add("target %q: unknown modality %q", name, m)
			}
			mods[m] = true
		}
		native := map[string]map[string]bool{}
		for k, vals := range t.Native {
			set := map[string]bool{}
			for _, v := range vals {
				set[v] = true
			}
			native[k] = set
		}
		for h := range t.Headers {
			if isSensitiveHeader(h) {
				e.add("target %q: header %q must come from credentials", name, h)
			}
		}
		snap.Targets[name] = &CTarget{Name: name, Provider: p, Model: t.Model, Modalities: mods, Spec: t, native: native}
	}

	chains := map[string][]*CStage{}
	for name, stages := range doc.Chains {
		chains[name] = compileChain(&e, snap, "chain "+name, stages)
	}

	for name, s := range doc.Scenes {
		where := "scene " + name
		if !namePattern.MatchString(name) {
			e.add("%s: invalid name", where)
		}
		cs := &CScene{Name: name, Spec: s, Budget: ms(s.BudgetMS), Callers: map[string]bool{}, Modalities: map[string]bool{}}
		if s.BudgetMS < 100 || s.BudgetMS > 900000 {
			e.add("%s: budget_ms must be within [100, 900000]", where)
		}
		cs.Replay = outcome.Replay(s.Replay)
		if cs.Replay == "" {
			cs.Replay = outcome.ReplayFull
		}
		if !validReplay(cs.Replay) {
			e.add("%s: unknown replay %q", where, s.Replay)
		}
		cs.Priority = s.Priority
		if cs.Priority == "" {
			cs.Priority = "standard"
		}
		if !validPriority(cs.Priority) {
			e.add("%s: unknown priority %q", where, s.Priority)
		}
		if s.OnContentFilter != "" && s.OnContentFilter != "terminal" && s.OnContentFilter != "next" {
			e.add("%s: on_content_filter must be terminal or next", where)
		}
		if s.RoutingKey != "" && s.RoutingKey != "request_id" && s.RoutingKey != "header" {
			e.add("%s: routing_key must be request_id or header", where)
		}
		if s.MaxConcurrency < 0 {
			e.add("%s: max_concurrency must be >= 0", where)
		}
		for _, c := range s.Callers {
			cs.Callers[c] = true
		}
		for _, m := range s.Contract.Modalities {
			if !modalities[m] {
				e.add("%s: unknown contract modality %q", where, m)
			}
			cs.Modalities[m] = true
		}
		cs.Hash = resolveHash(&e, where, s.Hash, Hash{Mode: "zr_v1"})
		validateExhausted(&e, where, s.OnExhausted)
		cs.OnExhausted = s.OnExhausted

		switch {
		case len(s.Chain) > 0 && s.ChainRef != "":
			e.add("%s: chain and chain_ref are mutually exclusive", where)
		case s.ChainRef != "":
			if c, ok := chains[s.ChainRef]; ok {
				cs.Chain = c
			} else {
				e.add("%s: unknown chain_ref %q", where, s.ChainRef)
			}
		case len(s.Chain) > 0:
			cs.Chain = compileChain(&e, snap, where, s.Chain)
		default:
			e.add("%s: chain or chain_ref is required", where)
		}
		checkBudget(&e, where, cs.Budget, cs.Chain)

		seenRule := map[string]bool{}
		for i, r := range s.Rules {
			rw := fmt.Sprintf("%s rule[%d]", where, i)
			if r.Name == "" || seenRule[r.Name] {
				e.add("%s: rule name must be unique and non-empty", rw)
			}
			seenRule[r.Name] = true
			for _, g := range r.Match.Model {
				if _, err := path.Match(g, ""); err != nil {
					e.add("%s: bad model glob %q", rw, g)
				}
			}
			cr := &CRule{Spec: r}
			if r.ChainRef != "" {
				if c, ok := chains[r.ChainRef]; ok {
					cr.Chain = c
				} else {
					e.add("%s: unknown chain_ref %q", rw, r.ChainRef)
				}
			}
			if o := r.Override; o != nil {
				if o.BudgetMS != 0 && (o.BudgetMS < 100 || o.BudgetMS > 900000) {
					e.add("%s: override.budget_ms out of range", rw)
				}
				if o.Replay != "" && !validReplay(outcome.Replay(o.Replay)) {
					e.add("%s: override.replay unknown", rw)
				}
				if o.Priority != "" && !validPriority(o.Priority) {
					e.add("%s: override.priority unknown", rw)
				}
				validateExhausted(&e, rw, o.OnExhausted)
			}
			if r.ChainRef == "" && r.Override == nil {
				e.add("%s: needs chain_ref or override", rw)
			}
			cs.Rules = append(cs.Rules, cr)
		}
		snap.Scenes[name] = cs
	}
	if err := e.err(); err != nil {
		return nil, err
	}
	return snap, nil
}

func compileChain(e *errs, snap *Snapshot, where string, stages []Stage) []*CStage {
	if len(stages) == 0 || len(stages) > 8 {
		e.add("%s: chain needs 1-8 stages", where)
	}
	var out []*CStage
	for i, st := range stages {
		sw := fmt.Sprintf("%s stage[%d]", where, i)
		cs := &CStage{Index: i, Spec: st, Pick: st.Pick, RetryOn: map[outcome.Class]bool{}, EnterOn: map[outcome.Class]bool{}}
		if st.Name == "" {
			e.add("%s: name is required", sw)
		}
		if cs.Pick == "" {
			cs.Pick = "weighted"
		}
		if cs.Pick != "weighted" && cs.Pick != "lane" && cs.Pick != "ordered" {
			e.add("%s: pick must be weighted, lane or ordered", sw)
		}
		if len(st.Candidates) == 0 || len(st.Candidates) > 32 {
			e.add("%s: needs 1-32 candidates", sw)
		}
		seen := map[string]bool{}
		total := 0
		for j, c := range st.Candidates {
			t := snap.Targets[c.Target]
			if t == nil {
				e.add("%s candidate[%d]: unknown target %q", sw, j, c.Target)
				continue
			}
			if seen[c.Target] {
				e.add("%s: target %q repeated", sw, c.Target)
			}
			seen[c.Target] = true
			w := c.Weight
			if w == 0 && cs.Pick != "lane" {
				w = 1
			}
			if w < 0 || w > 10000 {
				e.add("%s candidate[%d]: weight out of range", sw, j)
			}
			total += w
			if f := c.Fallback; f != nil {
				if f.HTTPStatus != nil {
					for _, code := range *f.HTTPStatus {
						if code < 400 || code > 599 {
							e.add("%s candidate[%d]: http_status %d out of range", sw, j, code)
						}
					}
				}
				if f.ReserveMS != nil && *f.ReserveMS < 0 {
					e.add("%s candidate[%d]: reserve_ms must be >= 0", sw, j)
				}
			}
			cs.Candidates = append(cs.Candidates, CCandidate{Target: t, Weight: w, Fallback: c.Fallback})
		}
		switch st.Default {
		case "":
		case "skip":
			if cs.Pick != "lane" {
				e.add("%s: default skip is only valid with pick: lane", sw)
			}
			cs.DefaultSkip = true
		default:
			if t := snap.Targets[st.Default]; t != nil {
				cs.DefaultTarget = t
			} else {
				e.add("%s: unknown default target %q", sw, st.Default)
			}
		}
		if cs.Pick == "lane" {
			cs.Hash = st.Hash
		}
		if st.Hash != nil {
			h := resolveHash(e, sw, st.Hash, Hash{Mode: "zr_v1"})
			cs.Hash = &h
		}
		modulus := 100
		if cs.Hash != nil && cs.Hash.Modulus > 0 {
			modulus = cs.Hash.Modulus
		}
		if (cs.Pick == "lane" || cs.DefaultTarget != nil) && total > modulus {
			e.add("%s: weights sum %d exceeds %d", sw, total, modulus)
		}
		if cs.Pick == "lane" && cs.DefaultTarget == nil && !cs.DefaultSkip && total < modulus {
			e.add("%s: lane weights sum below %d without default", sw, modulus)
		}
		cs.AttemptTimeout = ms(st.AttemptTimeoutMS)
		cs.TTFTTimeout = ms(st.TTFTTimeoutMS)
		cs.MinStart = ms(st.MinStartMS)
		if st.MinStartMS == 0 {
			cs.MinStart = snap.Defaults.MinStart
		}
		cs.Guarantee = ms(st.GuaranteeMS)
		if st.AttemptTimeoutMS < 0 || st.TTFTTimeoutMS < 0 || st.MinStartMS < 0 || st.GuaranteeMS < 0 {
			e.add("%s: durations must be >= 0", sw)
		}
		cs.MaxAttemptsPerTarget = st.MaxAttemptsPerTarget
		if cs.MaxAttemptsPerTarget == 0 {
			cs.MaxAttemptsPerTarget = 1
		}
		cs.MaxAttempts = st.MaxAttempts
		if cs.MaxAttempts == 0 {
			cs.MaxAttempts = min((len(st.Candidates)+boolInt(cs.DefaultTarget != nil))*cs.MaxAttemptsPerTarget, 8)
		}
		if cs.MaxAttempts < 1 || cs.MaxAttempts > 8 || cs.MaxAttemptsPerTarget < 1 || cs.MaxAttemptsPerTarget > 3 {
			e.add("%s: max_attempts in [1,8], max_attempts_per_target in [1,3]", sw)
		}
		fill := func(dst map[outcome.Class]bool, list []string, def []outcome.Class, field string) {
			if list == nil {
				for _, c := range def {
					dst[c] = true
				}
				return
			}
			for _, name := range list {
				c := outcome.Class(name)
				if !outcome.Known(c) || c == outcome.OK || outcome.Terminal(c) {
					e.add("%s: %s has invalid outcome %q", sw, field, name)
				}
				dst[c] = true
			}
		}
		fill(cs.RetryOn, st.RetryOn, defaultRetryOn, "retry_on")
		fill(cs.EnterOn, st.EnterOn, defaultEnterOn, "enter_on")
		out = append(out, cs)
	}
	return out
}

func checkBudget(e *errs, where string, budget time.Duration, chain []*CStage) {
	var guarantees time.Duration
	for _, st := range chain {
		guarantees += st.Guarantee
		if st.AttemptTimeout > budget {
			e.add("%s stage %q: attempt_timeout_ms exceeds budget_ms", where, st.Spec.Name)
		}
	}
	if guarantees > budget {
		e.add("%s: sum of guarantee_ms exceeds budget_ms", where)
	}
}

func resolveHash(e *errs, where string, h *Hash, def Hash) Hash {
	if h == nil {
		return def
	}
	out := *h
	if out.Mode == "" {
		out.Mode = "zr_v1"
	}
	switch out.Mode {
	case "zr_v1":
		if out.Input != "" || out.Modulus != 0 {
			e.add("%s: hash input/modulus only apply to compat mode", where)
		}
	case "compat":
		if out.Input == "" {
			e.add("%s: compat hash needs input", where)
		}
		if out.Modulus == 0 {
			out.Modulus = 100
		}
		if out.Modulus < 2 || out.Modulus > 1000000 {
			e.add("%s: compat modulus out of range", where)
		}
		rest := templateVar.ReplaceAllString(out.Input, "")
		if strings.ContainsAny(rest, "{}") {
			e.add("%s: compat input has unknown variables", where)
		}
	default:
		e.add("%s: unknown hash mode %q", where, out.Mode)
	}
	return out
}

var templateVar = regexp.MustCompile(`\{(caller|scene|model|request_id|route_key)\}`)

func validateExhausted(e *errs, where string, x *Exhausted) {
	if x == nil {
		return
	}
	switch x.Action {
	case "error":
	case "static":
		if len(x.Body) == 0 || !json.Valid(x.Body) {
			e.add("%s: on_exhausted static needs a JSON body", where)
		}
		if x.Status != 0 && (x.Status < 200 || x.Status > 299) {
			e.add("%s: on_exhausted static status must be 2xx", where)
		}
	default:
		e.add("%s: on_exhausted action must be error or static", where)
	}
}

func validReplay(r outcome.Replay) bool {
	return r == outcome.ReplayFull || r == outcome.ReplayDefiniteOnly || r == outcome.ReplayPreSubmitOnly
}

func validPriority(p string) bool { return p == "critical" || p == "standard" || p == "batch" }

func isSensitiveHeader(h string) bool {
	switch strings.ToLower(h) {
	case "authorization", "x-api-key", "api-key", "proxy-authorization", "cookie":
		return true
	}
	return false
}

func mergeBreaker(base BreakerConfig, o *BreakerConfig) BreakerConfig {
	if o == nil {
		return base
	}
	out := base
	if o.WindowMS > 0 {
		out.WindowMS = o.WindowMS
	}
	if o.MinSamples > 0 {
		out.MinSamples = o.MinSamples
	}
	if o.OpenRatio > 0 {
		out.OpenRatio = o.OpenRatio
	}
	if o.FastTripCount > 0 {
		out.FastTripCount = o.FastTripCount
	}
	if o.FastTripMS > 0 {
		out.FastTripMS = o.FastTripMS
	}
	if o.CooldownMS > 0 {
		out.CooldownMS = o.CooldownMS
	}
	if o.MaxCooldownMS > 0 {
		out.MaxCooldownMS = o.MaxCooldownMS
	}
	out.Disabled = o.Disabled
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
