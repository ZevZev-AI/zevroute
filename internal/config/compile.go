package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/catalog"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/secrets"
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
	Dialects  map[string]*CDialect
	Defaults  CDefaults
	// Plugins by name.
	Plugins map[string]*CPlugin
	// Preprocessors and ObjectStores by name.
	Preprocessors map[string]*CPreprocessor
	ObjectStores  map[string]*CObjectStore
}

// CDefaults are resolved global defaults.
type CDefaults struct {
	MinStart         time.Duration
	MaxReserveRatio  float64
	Breaker          BreakerConfig
	CanaryMaxPercent float64
}

// CProvider is a compiled provider.
type CProvider struct {
	Name string
	Spec Provider
	// Status is the effective lifecycle status (default enabled).
	Status      string
	FaultDomain string
	Semantics   outcome.Semantics
	Breaker     BreakerConfig
	Dialect     *CDialect
	// Vars are the dialect vars with the provider's dialect_vars applied.
	Vars map[string]string
	// KeyAutoDisable has defaults applied.
	KeyAutoDisable CKeyAutoDisable
}

// CKeyAutoDisable is the effective key auto-disable policy.
type CKeyAutoDisable struct {
	Off      bool
	Failures int
	Window   time.Duration
}

// KeyAliases lists the provider's key aliases in order (k1, k2, ... where
// no alias is given).
func (p *CProvider) KeyAliases() []string {
	out := make([]string, len(p.Spec.Credentials))
	for i, c := range p.Spec.Credentials {
		out[i] = c.Alias
		if out[i] == "" {
			out[i] = fmt.Sprintf("k%d", i+1)
		}
	}
	return out
}

// CTarget is a compiled target.
type CTarget struct {
	Name       string
	Provider   *CProvider
	Model      string
	Modalities map[string]bool
	Spec       Target
	Preprocess *CTargetPreprocess
	native     map[string]map[string]bool
}

// BreakerKey names the breaker that guards t for scene, by the provider's
// breaker scope: the target name (default), provider:<name>, or
// <target>|<scene>.
func (t *CTarget) BreakerKey(scene string) string {
	switch t.Provider.Breaker.Scope {
	case ScopeProvider:
		return "provider:" + t.Provider.Name
	case ScopeTargetScene:
		return t.Name + "|" + scene
	}
	return t.Name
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
	Name string
	Spec Scene
	// Operation is chat or embeddings.
	Operation   string
	Replay      outcome.Replay
	Priority    string
	Budget      time.Duration
	Hash        Hash
	Callers     map[string]bool
	Modalities  map[string]bool
	Rules       []*CRule
	Chain       []*CStage
	OnExhausted *Exhausted
	Schedules   []*CSchedule
	Variants    []*CVariant
	// Prompts are the prompt variants by target name.
	Prompts map[string]*CPrompt
	// Shadow rules and their generation.
	Shadow           []*CShadow
	ShadowGeneration int
	// Cache is the context cache policy (nil: none).
	Cache *CContextCache
	// Models are the release's model rules (shared by every scene; nil:
	// none).
	Models *CModelRules
	// SchemaMode is output.schema (off, observe or enforce) and
	// SchemaMaxErrors its error cap.
	SchemaMode      string
	SchemaMaxErrors int
	// Integrity are the scene's integrity rules (after the dialect's).
	Integrity []CIntegrity
	// MaxPriority caps X-ZR-Priority ("": the plan's priority).
	MaxPriority string
	// LogicalModel answers with the caller's model name.
	LogicalModel bool
}

// CModelRules are the compiled model_rules and unknown_model.
type CModelRules struct {
	Rules []CModelRule
	// Unknown is nil when unknown models are not restricted.
	Unknown map[string]bool
}

// CModelRule is one compiled model rule.
type CModelRule struct {
	Model   string // lower-case glob
	Targets map[string]bool
}

// Allowed reports whether t may serve model; rule names what decided:
// the rule's model glob, "unknown_model", or "" when nothing applies.
// Requests without a model are not restricted.
func (m *CModelRules) Allowed(model string, t *CTarget) (ok bool, rule string) {
	if m == nil || model == "" {
		return true, ""
	}
	for _, r := range m.Rules {
		if hit, _ := path.Match(r.Model, model); hit {
			return r.Targets[t.Name], r.Model
		}
	}
	if m.Unknown != nil {
		return m.Unknown[t.Name], "unknown_model"
	}
	return true, ""
}

// CContextCache is a compiled context cache policy.
type CContextCache struct {
	Targets       map[string]bool
	Prefix        bool // system_and_prefix
	TTL           time.Duration
	RefreshBefore time.Duration
	MinTokens     int
}

// CShadow is a compiled shadow rule.
type CShadow struct {
	Name             string
	Target           *CTarget
	BasisPoints      int // out of 10000
	Timeout          time.Duration
	Delivery         string
	Mode             string
	Enqueue          string
	ExcludeIfPrimary bool
	Hash             Hash
	// Fields and Similarity are the compiled comparisons (empty / nil:
	// none).
	Fields     []CShadowField
	Similarity *CShadowSimilarity
}

// Compares reports whether the rule needs the primary's output text.
func (r *CShadow) Compares() bool { return len(r.Fields) > 0 || r.Similarity != nil }

// CShadowField is one compared JSON path.
type CShadowField struct {
	Name string // as configured; the metric label
	Path mapping.Path
}

// CShadowSimilarity is a compiled similarity comparison.
type CShadowSimilarity struct {
	Target   *CTarget
	MaxChars int
	Timeout  time.Duration
}

// CPrompt is a resolved prompt variant.
type CPrompt struct {
	Name string
	Mode string
	Text string
}

// CVariant is a compiled variant: BasisPoints out of 10000 requests.
type CVariant struct {
	Name        string
	BasisPoints int
	Chain       []*CStage
}

// CSchedule is a compiled schedule.
type CSchedule struct {
	Name    string
	Loc     *time.Location
	Windows [][2]int // minutes since local midnight, [start, end)
	Days    map[time.Weekday]bool
	Stage   string
	Weights map[string]int
}

// Active reports whether now falls in one of the busy windows. A window that
// crosses midnight belongs to the day it starts on.
func (s *CSchedule) Active(now time.Time) bool {
	t := now.In(s.Loc)
	m := t.Hour()*60 + t.Minute()
	day := func(d time.Weekday) bool { return len(s.Days) == 0 || s.Days[d] }
	for _, w := range s.Windows {
		a, b := w[0], w[1]
		switch {
		case a == b:
			if day(t.Weekday()) {
				return true
			}
		case a < b:
			if m >= a && m < b && day(t.Weekday()) {
				return true
			}
		default:
			if (m >= a && day(t.Weekday())) || (m < b && day(t.AddDate(0, 0, -1).Weekday())) {
				return true
			}
		}
	}
	return false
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
	// EnterBelow and EnterAtLeast (enter_on "elapsed<N" / "elapsed>=N")
	// also require the previous attempt's duration to be below / at least
	// N; 0 is no condition. A request that fails them skips this stage.
	EnterBelow   time.Duration
	EnterAtLeast time.Duration
	// HedgeAfter and HedgeMaxRatio apply to pick: hedged.
	HedgeAfter    time.Duration
	HedgeMaxRatio float64
	// SpillDepth is spillover_max_depth (1 when unset).
	SpillDepth int
}

// CCandidate is a compiled candidate.
type CCandidate struct {
	Target    *CTarget
	Weight    int
	Fallback  *CandidateFallback
	Adaptive  bool
	Spillover *CTarget
	// Priority orders groups: higher is tried first (selector candidates
	// take their provider's priority; explicit candidates are 0).
	Priority int
	// Selected marks candidates a selector added.
	Selected bool
}

var defaultEnterOn = []outcome.Class{
	outcome.ConnectFailed, outcome.Overloaded, outcome.Unavailable, outcome.Timeout,
	outcome.Broken, outcome.InvalidOutput, outcome.SchemaMismatch, outcome.UpstreamAuth, outcome.Skipped,
	outcome.ContentFiltered,
}

var defaultRetryOn = []outcome.Class{outcome.ConnectFailed, outcome.Overloaded}

// DefaultBreaker holds the breaker defaults from the design.
var DefaultBreaker = BreakerConfig{
	WindowMS: 30000, MinSamples: 20, OpenRatio: 0.5,
	FastTripCount: 3, FastTripMS: 10000,
	CooldownMS: 30000, MaxCooldownMS: 900000,
	RampSteps: []int{5, 10, 25, 50, 100}, RampStepMS: 60000, RampMinSamples: 20, RampMaxFailRatio: 0.25,
	State: "local",
}

// Decode parses YAML or JSON strictly: unknown fields reject the document.
func Decode(data []byte) (*Document, error) {
	if len(data) > MaxDocumentBytes {
		return nil, fmt.Errorf("document exceeds %d bytes", MaxDocumentBytes)
	}
	var doc Document
	if err := decodeStrict(data, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

// decodeStrict decodes one YAML or JSON document, rejecting unknown fields.
func decodeStrict(data []byte, v any) error {
	jsonData, err := yaml.YAMLToJSON(data)
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(jsonData))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("decode: expected exactly one document")
	}
	return nil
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

var modalities = map[string]bool{"text": true, "image": true, "audio": true, "video": true, "file": true}

// Compile validates the whole graph and builds the snapshot.
func Compile(doc *Document) (*Snapshot, error) {
	var e errs
	if doc.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %d (this build supports %d)", doc.SchemaVersion, SchemaVersion)
	}
	snap := &Snapshot{Providers: map[string]*CProvider{}, Targets: map[string]*CTarget{}, Scenes: map[string]*CScene{}, Dialects: map[string]*CDialect{}}
	snap.Plugins = compilePlugins(&e, doc)
	dr := &dialectResolver{e: &e, release: doc.Dialects, compiled: map[string]*CDialect{}, visiting: map[string]bool{}, plugins: snap.Plugins}
	for name := range doc.Dialects {
		if !namePattern.MatchString(name) {
			e.add("dialect %q: invalid name", name)
		}
		if d := dr.get(name); d != nil {
			snap.Dialects[name] = d
		}
	}

	d := doc.Defaults
	snap.Defaults.MinStart = ms(d.MinStartMS)
	if d.MinStartMS == 0 {
		snap.Defaults.MinStart = time.Second
	}
	snap.Defaults.MaxReserveRatio = d.MaxReserveRatio
	snap.Defaults.CanaryMaxPercent = d.CanaryMaxPercent
	if d.CanaryMaxPercent == 0 {
		snap.Defaults.CanaryMaxPercent = 5
	}
	if d.CanaryMaxPercent < 0 || d.CanaryMaxPercent >= 100 {
		e.add("defaults: canary_max_percent must be in [0, 100)")
	}
	if d.MaxReserveRatio == 0 {
		snap.Defaults.MaxReserveRatio = 0.5
	}
	if d.MaxReserveRatio < 0 || d.MaxReserveRatio > 0.9 || d.MinStartMS < 0 {
		e.add("defaults: max_reserve_ratio must be in (0,0.9] and min_start_ms >= 0")
	}
	snap.Defaults.Breaker = mergeBreaker(DefaultBreaker, d.Breaker)
	validateBreaker(&e, "defaults", snap.Defaults.Breaker)

	if len(doc.Providers) == 0 || len(doc.Targets) == 0 || len(doc.Scenes) == 0 {
		e.add("providers, targets and scenes are all required")
	}

	for name, p := range doc.Providers {
		if !namePattern.MatchString(name) {
			e.add("provider %q: invalid name", name)
		}
		var dialect *CDialect
		var vars map[string]string
		if p.Dialect == "" {
			e.add("provider %q: dialect is required (built-in: %s)", name, strings.Join(catalog.DialectNames(), ", "))
		} else if _, _, ok := dr.spec(p.Dialect); !ok {
			e.add("provider %q: unknown dialect %q (built-in: %s)", name, p.Dialect, strings.Join(catalog.DialectNames(), ", "))
		} else if dialect = dr.get(p.Dialect); dialect != nil {
			snap.Dialects[p.Dialect] = dialect
			vars = mergeMap(dialect.Vars, p.DialectVars)
			checkDialectVars(&e, "provider "+name, dialect, vars)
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
			if !validCredentialRef(c.Ref) {
				e.add("provider %q: credentials[%d] must be secret://<id>, env:// or file://", name, i)
			}
			if c.Weight < 0 || c.Weight > 10000 {
				e.add("provider %q: credentials[%d] weight out of range", name, i)
			}
		}
		if q := p.Limits.WindowQuota; q != nil {
			if q.Requests < 1 || q.WindowMS < 1000 {
				e.add("provider %q: window_quota needs requests >= 1 and window_ms >= 1000", name)
			}
			if q.Scope != "" && q.Scope != "provider" && q.Scope != "provider_scene" {
				e.add("provider %q: window_quota scope must be provider or provider_scene", name)
			}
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
		status := p.Status
		if status == "" {
			status = StatusEnabled
		}
		if !containsStr(Statuses, status) {
			e.add("provider %q: status must be one of %v", name, Statuses)
		}
		for _, tg := range p.Tags {
			if !tagPattern.MatchString(tg) {
				e.add("provider %q: invalid tag %q", name, tg)
			}
		}
		if p.Priority < -1000 || p.Priority > 1000 || p.Weight < 0 || p.Weight > 10000 {
			e.add("provider %q: priority must be in [-1000, 1000] and weight in [0, 10000]", name)
		}
		if len(p.PriorityValues) > 0 {
			checkPriorityValues(&e, fmt.Sprintf("provider %q: priority_values", name), p.PriorityValues)
			if dialect != nil && !dialect.Priority.Sends() {
				e.add("provider %q: priority_values need the dialect's priority.header or priority.field", name)
			}
		}
		for i, h := range p.KeyBaseURLHosts {
			if !hostPattern.MatchString(h) {
				e.add("provider %q: key_base_url_hosts[%d] must be a lower-case host name (optionally :port)", name, i)
			}
		}
		br := mergeBreaker(snap.Defaults.Breaker, p.Breaker)
		validateBreaker(&e, "provider "+name, br)
		kad := CKeyAutoDisable{Failures: 5, Window: 10 * time.Minute}
		if k := p.KeyAutoDisable; k != nil {
			kad.Off = k.Off
			if k.Failures != 0 {
				kad.Failures = k.Failures
			}
			if k.WindowMS != 0 {
				kad.Window = ms(k.WindowMS)
			}
			if kad.Failures < 1 || kad.Failures > 1000 {
				e.add("provider %q: key_auto_disable failures must be in [1, 1000]", name)
			}
			if kad.Window < time.Second || kad.Window > 24*time.Hour {
				e.add("provider %q: key_auto_disable window_ms must be in [1000, 86400000]", name)
			}
		}
		snap.Providers[name] = &CProvider{Name: name, Spec: p, Status: status, FaultDomain: fd, Semantics: sem, Breaker: br, Dialect: dialect, Vars: vars,
			KeyAutoDisable: kad}
	}

	snap.ObjectStores = compileObjectStores(&e, doc)
	snap.Preprocessors = compilePreprocessors(&e, doc, snap.ObjectStores)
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
		if pr := t.Pricing; pr != nil {
			bad := func(v float64) bool { return v < 0 || v > 1e6 }
			if bad(pr.InputPerMTok) || bad(pr.OutputPerMTok) || pr.CachedInputPerMTok != nil && bad(*pr.CachedInputPerMTok) || pr.CacheWritePerMTok != nil && bad(*pr.CacheWritePerMTok) {
				e.add("target %q: pricing must be within [0, 1000000] per million tokens", name)
			}
			if pr.Currency == "" {
				cp := *pr
				cp.Currency = "USD"
				t.Pricing = &cp
			} else if len(pr.Currency) != 3 || strings.ToUpper(pr.Currency) != pr.Currency {
				e.add("target %q: pricing currency must be a 3-letter code such as USD", name)
			}
		}
		if len(t.PriorityValues) > 0 {
			checkPriorityValues(&e, fmt.Sprintf("target %q: priority_values", name), t.PriorityValues)
			if p.Dialect != nil && !p.Dialect.Priority.Sends() {
				e.add("target %q: priority_values need the dialect's priority.header or priority.field", name)
			}
		}
		snap.Targets[name] = &CTarget{Name: name, Provider: p, Model: t.Model, Modalities: mods, Spec: t, native: native,
			Preprocess: compileTargetPreprocess(&e, "target "+name, t.Preprocess, snap.Preprocessors)}
	}

	for name, text := range doc.Prompts {
		if !namePattern.MatchString(name) {
			e.add("prompt %q: invalid name", name)
		}
		if strings.TrimSpace(text) == "" || len(text) > maxPromptBytes {
			e.add("prompt %q: must be non-empty and at most %d bytes", name, maxPromptBytes)
		}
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
		cs.MaxPriority = s.MaxPriority
		if s.MaxPriority != "" && !validPriority(s.MaxPriority) {
			e.add("%s: unknown max_priority %q", where, s.MaxPriority)
		}
		if r := s.Response; r != nil {
			switch r.Model {
			case "", ResponseModelUpstream:
			case ResponseModelLogical:
				cs.LogicalModel = true
			default:
				e.add("%s: response.model must be upstream or logical", where)
			}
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
		checkHedge(&e, where, cs.Replay, cs.Chain)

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
			ruleReplay, ruleChain := cs.Replay, cs.Chain
			if r.Override != nil && r.Override.Replay != "" {
				ruleReplay = outcome.Replay(r.Override.Replay)
			}
			if cr.Chain != nil {
				ruleChain = cr.Chain
			}
			checkHedge(&e, rw, ruleReplay, ruleChain)
			if r.ChainRef == "" && r.Override == nil {
				e.add("%s: needs chain_ref or override", rw)
			}
			cs.Rules = append(cs.Rules, cr)
		}

		var bp int
		seenVariant := map[string]bool{}
		for i, v := range s.Variants {
			vw := fmt.Sprintf("%s variant[%d]", where, i)
			if !namePattern.MatchString(v.Name) || seenVariant[v.Name] {
				e.add("%s: name must be unique and valid", vw)
			}
			seenVariant[v.Name] = true
			points := int(math.Round(v.Percent * 100))
			if v.Percent <= 0 || v.Percent > 100 || math.Abs(float64(points)-v.Percent*100) > 1e-6 {
				e.add("%s: percent must be in (0, 100] with at most two decimals", vw)
			}
			bp += points
			c, ok := chains[v.ChainRef]
			if !ok {
				e.add("%s: unknown chain_ref %q", vw, v.ChainRef)
			}
			checkBudget(&e, vw, cs.Budget, c)
			checkHedge(&e, vw, cs.Replay, c)
			cs.Variants = append(cs.Variants, &CVariant{Name: v.Name, BasisPoints: points, Chain: c})
		}
		if bp > 10000 {
			e.add("%s: variant percents sum above 100", where)
		}

		// Stages a schedule may refer to: the scene chain plus rule and
		// variant chains.
		stagesByName := map[string][]*CStage{}
		collect := func(chain []*CStage) {
			for _, st := range chain {
				stagesByName[st.Spec.Name] = append(stagesByName[st.Spec.Name], st)
			}
		}
		collect(cs.Chain)
		for _, r := range cs.Rules {
			collect(r.Chain)
		}
		for _, v := range cs.Variants {
			collect(v.Chain)
		}
		for i, sc := range s.Schedules {
			cs.Schedules = append(cs.Schedules, compileSchedule(&e, fmt.Sprintf("%s schedule[%d]", where, i), sc, stagesByName[sc.Stage]))
		}
		for target, pv := range s.PromptVariants {
			pw := fmt.Sprintf("%s prompt_variants[%s]", where, target)
			if snap.Targets[target] == nil {
				e.add("%s: unknown target", pw)
			}
			mode := pv.Mode
			if mode == "" {
				mode = PromptReplaceSystem
			}
			if mode != PromptReplaceSystem && mode != PromptPrependSystem && mode != PromptAppendSystem {
				e.add("%s: mode must be replace_system, prepend_system or append_system", pw)
			}
			text, ok := doc.Prompts[pv.Prompt]
			if !ok {
				e.add("%s: unknown prompt %q", pw, pv.Prompt)
			}
			if cs.Prompts == nil {
				cs.Prompts = map[string]*CPrompt{}
			}
			cs.Prompts[target] = &CPrompt{Name: pv.Prompt, Mode: mode, Text: text}
		}
		cs.ShadowGeneration = s.ShadowGeneration
		if s.ShadowGeneration < 0 {
			e.add("%s: shadow_generation must be >= 0", where)
		}
		seenShadow := map[string]bool{}
		for i, r := range s.Shadow {
			sw := fmt.Sprintf("%s shadow[%d]", where, i)
			if !namePattern.MatchString(r.Name) || seenShadow[r.Name] {
				e.add("%s: name must be unique and valid", sw)
			}
			seenShadow[r.Name] = true
			cr := &CShadow{Name: r.Name, Target: snap.Targets[r.Target], ExcludeIfPrimary: r.ExcludeIfPrimary,
				Delivery: r.Delivery, Mode: r.Mode, Enqueue: r.Enqueue, Timeout: ms(r.TimeoutMS)}
			if cr.Target == nil {
				e.add("%s: unknown target %q", sw, r.Target)
			} else if cr.Target.Provider.Status == StatusDisabled {
				e.add("%s: target %q belongs to a disabled provider", sw, r.Target)
			}
			cr.BasisPoints = int(math.Round(r.Percent * 100))
			if r.Percent <= 0 || r.Percent > 100 || math.Abs(float64(cr.BasisPoints)-r.Percent*100) > 1e-6 {
				e.add("%s: percent must be in (0, 100] with at most two decimals", sw)
			}
			if r.TimeoutMS == 0 {
				cr.Timeout = 30 * time.Second
			} else if r.TimeoutMS < 100 || r.TimeoutMS > 900000 {
				e.add("%s: timeout_ms must be within [100, 900000]", sw)
			}
			if cr.Delivery == "" {
				cr.Delivery = ShadowInline
			}
			switch cr.Delivery {
			case ShadowInline:
				if cr.Mode == "" {
					cr.Mode = ShadowAfter
				}
				if cr.Mode != ShadowAfter && cr.Mode != ShadowConcurrent {
					e.add("%s: mode must be after or concurrent", sw)
				}
				if cr.Enqueue != "" {
					e.add("%s: enqueue applies to durable delivery only", sw)
				}
			case ShadowDurable:
				if cr.Mode != "" {
					e.add("%s: mode applies to inline delivery only", sw)
				}
				if cr.Enqueue == "" {
					cr.Enqueue = ShadowAfterPrimary
				}
				if cr.Enqueue != ShadowAfterPrimary && cr.Enqueue != ShadowBeforePrimary {
					e.add("%s: enqueue must be after_primary or before_primary", sw)
				}
			default:
				e.add("%s: delivery must be inline or durable", sw)
			}
			cr.Hash = resolveHash(&e, sw, r.Hash, Hash{Mode: "zr_v1"})
			if c := r.Compare; c != nil {
				compileShadowCompare(&e, snap, sw+" compare", c, cr)
			}
			cs.Shadow = append(cs.Shadow, cr)
		}
		if cc := s.ContextCache; cc != nil {
			cw := where + " context_cache"
			c := &CContextCache{Targets: map[string]bool{}, TTL: ms(cc.TTLMS), RefreshBefore: ms(cc.RefreshBeforeMS), MinTokens: cc.MinTokens}
			if len(cc.Targets) == 0 {
				e.add("%s: targets is required", cw)
			}
			for _, t := range cc.Targets {
				if snap.Targets[t] == nil {
					e.add("%s: unknown target %q", cw, t)
				}
				c.Targets[t] = true
			}
			switch cc.Key {
			case "", CacheKeySystem:
			case CacheKeySystemAndPrefix:
				c.Prefix = true
			default:
				e.add("%s: key must be system or system_and_prefix", cw)
			}
			if cc.TTLMS == 0 {
				c.TTL = time.Hour
			} else if cc.TTLMS < 60000 || cc.TTLMS > 7*24*3600000 {
				e.add("%s: ttl_ms must be within [60000, 604800000]", cw)
			}
			if cc.RefreshBeforeMS == 0 {
				c.RefreshBefore = 5 * time.Minute
			}
			if c.RefreshBefore < 0 || c.RefreshBefore >= c.TTL {
				e.add("%s: refresh_before_ms must be below ttl_ms", cw)
			}
			if cc.MinTokens == 0 {
				c.MinTokens = 1024
			} else if cc.MinTokens < 0 {
				e.add("%s: min_tokens must be >= 0", cw)
			}
			cs.Cache = c
		}
		checkOperation(&e, where, cs)
		snap.Scenes[name] = cs
	}
	if models := compileModelRules(&e, snap, doc.ModelRules, doc.UnknownModel); models != nil {
		for _, cs := range snap.Scenes {
			cs.Models = models
		}
	}
	if err := e.err(); err != nil {
		return nil, err
	}
	return snap, nil
}

func compileShadowCompare(e *errs, snap *Snapshot, where string, c *ShadowCompare, cr *CShadow) {
	if len(c.Fields) == 0 && c.Similarity == nil {
		e.add("%s: needs fields or similarity", where)
	}
	if len(c.Fields) > 16 {
		e.add("%s: at most 16 fields", where)
	}
	seen := map[string]bool{}
	for _, f := range c.Fields {
		p, err := mapping.ParsePath(f, true)
		if err != nil {
			e.add("%s: field %q: %v", where, f, err)
			continue
		}
		if seen[f] {
			e.add("%s: field %q listed twice", where, f)
		}
		seen[f] = true
		cr.Fields = append(cr.Fields, CShadowField{Name: f, Path: p})
	}
	if s := c.Similarity; s != nil {
		cs := &CShadowSimilarity{Target: snap.Targets[s.Target], MaxChars: s.MaxChars, Timeout: ms(s.TimeoutMS)}
		switch {
		case cs.Target == nil:
			e.add("%s: similarity: unknown target %q", where, s.Target)
		case !cs.Target.Spec.Capabilities.Embedding:
			e.add("%s: similarity: target %q is not an embedding model", where, s.Target)
		}
		if cs.MaxChars == 0 {
			cs.MaxChars = 8000
		} else if cs.MaxChars < 100 || cs.MaxChars > 100000 {
			e.add("%s: similarity max_chars must be within [100, 100000]", where)
		}
		if s.TimeoutMS == 0 {
			cs.Timeout = 10 * time.Second
		} else if s.TimeoutMS < 100 || s.TimeoutMS > 120000 {
			e.add("%s: similarity timeout_ms must be within [100, 120000]", where)
		}
		cr.Similarity = cs
	}
}

// compileModelRules resolves the target lists; each entry must name or
// match at least one target.
func compileModelRules(e *errs, snap *Snapshot, rules []ModelRule, unknown *ModelScope) *CModelRules {
	if len(rules) == 0 && unknown == nil {
		return nil
	}
	resolve := func(where string, sc ModelScope) map[string]bool {
		if len(sc.Targets) == 0 {
			e.add("%s: targets is required", where)
		}
		out := map[string]bool{}
		for _, pat := range sc.Targets {
			if _, err := path.Match(pat, ""); err != nil {
				e.add("%s: bad target glob %q", where, pat)
				continue
			}
			n := 0
			for name := range snap.Targets {
				if ok, _ := path.Match(pat, name); ok {
					out[name] = true
					n++
				}
			}
			if n == 0 {
				e.add("%s: %q matches no target", where, pat)
			}
		}
		return out
	}
	m := &CModelRules{}
	seen := map[string]bool{}
	for i, r := range rules {
		where := fmt.Sprintf("model_rules[%d]", i)
		glob := strings.ToLower(strings.TrimSpace(r.Model))
		if glob == "" {
			e.add("%s: model is required", where)
		} else if _, err := path.Match(glob, ""); err != nil {
			e.add("%s: bad model glob %q", where, r.Model)
		} else if seen[glob] {
			e.add("%s: model %q is already ruled above", where, r.Model)
		}
		seen[glob] = true
		m.Rules = append(m.Rules, CModelRule{Model: glob, Targets: resolve(where, r.ModelScope)})
	}
	if unknown != nil {
		m.Unknown = resolve("unknown_model", *unknown)
	}
	return m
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
		if cs.Pick != "weighted" && cs.Pick != "lane" && cs.Pick != "ordered" && cs.Pick != "hedged" {
			e.add("%s: pick must be weighted, lane, ordered or hedged", sw)
		}
		if cs.Pick == "hedged" {
			cs.HedgeAfter = ms(st.HedgeAfterMS)
			cs.HedgeMaxRatio = st.HedgeMaxRatio
			if cs.HedgeMaxRatio == 0 {
				cs.HedgeMaxRatio = 0.1
			}
			if st.HedgeAfterMS <= 0 {
				e.add("%s: pick: hedged needs hedge_after_ms > 0", sw)
			}
			if cs.HedgeMaxRatio <= 0 || cs.HedgeMaxRatio > 1 {
				e.add("%s: hedge_max_ratio must be in (0, 1]", sw)
			}
			if len(st.Candidates) == 1 && st.Select == nil && st.Default == "" {
				e.add("%s: pick: hedged needs at least two candidates", sw)
			}
		} else if st.HedgeAfterMS != 0 || st.HedgeMaxRatio != 0 {
			e.add("%s: hedge_after_ms and hedge_max_ratio only apply to pick: hedged", sw)
		}
		if (len(st.Candidates) == 0 && st.Select == nil) || len(st.Candidates) > 32 {
			e.add("%s: needs 1-32 candidates or a select", sw)
		}
		if st.Select != nil && cs.Pick == "lane" {
			e.add("%s: select is not supported with pick: lane", sw)
		}
		if st.Select != nil && st.Default != "" {
			e.add("%s: default cannot be combined with select", sw)
		}
		if len(st.Weights) > 0 && st.Select == nil {
			e.add("%s: weights only apply to selected candidates", sw)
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
				if f.MaxElapsedMS != nil && *f.MaxElapsedMS <= 0 {
					e.add("%s candidate[%d]: max_elapsed_ms must be > 0", sw, j)
				}
			}
			cc := CCandidate{Target: t, Weight: w, Fallback: c.Fallback, Adaptive: c.Adaptive}
			if c.Spillover != "" {
				switch sp := snap.Targets[c.Spillover]; {
				case sp == nil:
					e.add("%s candidate[%d]: unknown spillover target %q", sw, j, c.Spillover)
				case sp == t:
					e.add("%s candidate[%d]: spillover must be another target", sw, j)
				default:
					cc.Spillover = sp
				}
				if !c.Adaptive {
					e.add("%s candidate[%d]: spillover requires adaptive: true", sw, j)
				}
			}
			cs.Candidates = append(cs.Candidates, cc)
		}
		if st.Select != nil && cs.Pick != "lane" {
			cs.Candidates = append(cs.Candidates, expandSelector(e, sw, snap, st, seen)...)
			if len(cs.Candidates) > 64 {
				e.add("%s: selector expands to %d candidates (max 64)", sw, len(cs.Candidates))
			}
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
			cs.MaxAttempts = max(1, min((len(cs.Candidates)+boolInt(cs.DefaultTarget != nil))*cs.MaxAttemptsPerTarget, 8))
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
		cs.SpillDepth = st.SpilloverMaxDepth
		if cs.SpillDepth == 0 {
			cs.SpillDepth = 1
		}
		if cs.SpillDepth < 1 || cs.SpillDepth > 4 {
			e.add("%s: spillover_max_depth must be 1..4", sw)
		} else if cs.SpillDepth > 1 {
			checkSpillChains(e, sw, cs)
		}
		fill(cs.RetryOn, st.RetryOn, defaultRetryOn, "retry_on")
		outcomes, elapsed := []string{}, false
		for _, item := range st.EnterOn {
			cond, ok := strings.CutPrefix(strings.ReplaceAll(item, " ", ""), "elapsed")
			if !ok {
				outcomes = append(outcomes, item)
				continue
			}
			elapsed = true
			op, dst := "<", &cs.EnterBelow
			if strings.HasPrefix(cond, ">=") {
				op, dst = ">=", &cs.EnterAtLeast
			}
			ms, err := strconv.Atoi(strings.TrimPrefix(cond, op))
			if !strings.HasPrefix(cond, op) || err != nil || ms <= 0 || *dst != 0 {
				e.add("%s: enter_on %q: want elapsed<N or elapsed>=N (milliseconds, once each)", sw, item)
				continue
			}
			*dst = time.Duration(ms) * time.Millisecond
		}
		if cs.EnterBelow != 0 && cs.EnterAtLeast >= cs.EnterBelow {
			e.add("%s: enter_on elapsed conditions leave no duration", sw)
		}
		enterOn := st.EnterOn
		if elapsed {
			// Only elapsed conditions: the default outcomes apply.
			enterOn = outcomes
			if len(outcomes) == 0 {
				enterOn = nil
			}
		}
		fill(cs.EnterOn, enterOn, defaultEnterOn, "enter_on")
		out = append(out, cs)
	}
	return out
}

// SpillNext is the spillover a share arriving at t continues to within st:
// t's first candidate entry, when adaptive with a spillover (nil
// otherwise).
func (st *CStage) SpillNext(t *CTarget) *CCandidate {
	for i := range st.Candidates {
		if c := &st.Candidates[i]; c.Target == t {
			if c.Adaptive && c.Spillover != nil {
				return c
			}
			return nil
		}
	}
	return nil
}

// checkSpillChains rejects spillover cycles and chains longer than the
// stage's spillover_max_depth.
func checkSpillChains(e *errs, where string, st *CStage) {
	for _, c := range st.Candidates {
		if !c.Adaptive || c.Spillover == nil {
			continue
		}
		path := []string{c.Target.Name}
		seen := map[*CTarget]bool{c.Target: true}
		for t := c.Spillover; t != nil; {
			path = append(path, t.Name)
			if seen[t] {
				e.add("%s: spillover cycle %s", where, strings.Join(path, " -> "))
				return
			}
			seen[t] = true
			if len(path)-1 > st.SpillDepth {
				e.add("%s: spillover chain %s is longer than spillover_max_depth %d", where, strings.Join(path, " -> "), st.SpillDepth)
				return
			}
			next := st.SpillNext(t)
			if next == nil {
				break
			}
			t = next.Spillover
		}
	}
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

// Operations a scene can serve.
const (
	OpChat       = "chat"
	OpEmbeddings = "embeddings"
)

// checkOperation keeps chat and embedding models apart: every target an
// embeddings scene can reach is an embedding model and vice versa, and
// chat-only features are refused on embeddings scenes.
func checkOperation(e *errs, where string, cs *CScene) {
	if h := cs.Spec.MaxPeerHops; h != nil && (*h < 0 || *h > 8) {
		e.add("%s: max_peer_hops must be 0..8", where)
	}
	cs.SchemaMode, cs.SchemaMaxErrors = "off", 3
	if o := cs.Spec.Output; o != nil {
		switch o.Schema {
		case "", "off":
		case "observe", "enforce":
			cs.SchemaMode = o.Schema
		default:
			e.add("%s: output.schema must be off, observe or enforce", where)
		}
		switch {
		case o.MaxErrors < 0 || o.MaxErrors > 20:
			e.add("%s: output.max_errors must be 0..20", where)
		case o.MaxErrors > 0:
			cs.SchemaMaxErrors = o.MaxErrors
		}
	}
	cs.Integrity = compileIntegrity(e, where, cs.Spec.Integrity)
	cs.Operation = cs.Spec.Contract.Operation
	if cs.Operation == "" {
		cs.Operation = OpChat
	}
	if cs.Operation != OpChat && cs.Operation != OpEmbeddings {
		e.add("%s: contract.operation must be chat or embeddings", where)
		return
	}
	embed := cs.Operation == OpEmbeddings
	if embed {
		s := cs.Spec
		if s.Contract.JSONOutput || len(s.PromptVariants) > 0 || len(s.Shadow) > 0 || s.ContextCache != nil || s.Output != nil {
			e.add("%s: json_output, output, prompt_variants, shadow and context_cache do not apply to embeddings scenes", where)
		}
		for _, m := range s.Contract.Modalities {
			if m != "text" {
				e.add("%s: embeddings scenes take text only", where)
			}
		}
	}
	chains := [][]*CStage{cs.Chain}
	for _, r := range cs.Rules {
		chains = append(chains, r.Chain)
	}
	for _, v := range cs.Variants {
		chains = append(chains, v.Chain)
	}
	seen := map[string]bool{}
	check := func(t *CTarget) {
		if t == nil || seen[t.Name] {
			return
		}
		seen[t.Name] = true
		switch {
		case embed && !t.Spec.Capabilities.Embedding:
			e.add("%s: target %q is not an embedding model (capabilities.embedding)", where, t.Name)
		case !embed && t.Spec.Capabilities.Embedding:
			e.add("%s: target %q is an embedding model; set contract.operation: embeddings", where, t.Name)
		}
		if embed && t.Preprocess != nil {
			e.add("%s: target %q has a preprocessor, which embeddings do not use", where, t.Name)
		}
	}
	for _, chain := range chains {
		for _, st := range chain {
			check(st.DefaultTarget)
			for _, c := range st.Candidates {
				// A selector may match both kinds; the planner leaves the
				// other kind out per request.
				if !c.Selected {
					check(c.Target)
				}
				check(c.Spillover)
			}
		}
	}
}

// checkHedge enforces design §4.5: a hedge sends the same request twice, so
// only replay: full scenes with stateless candidates may use it.
func checkHedge(e *errs, where string, replay outcome.Replay, chain []*CStage) {
	for _, st := range chain {
		if st.Pick != "hedged" {
			continue
		}
		if replay != outcome.ReplayFull {
			e.add("%s stage %q: pick: hedged needs replay: full", where, st.Spec.Name)
		}
		targets := []*CTarget{st.DefaultTarget}
		for _, c := range st.Candidates {
			targets = append(targets, c.Target)
		}
		for _, t := range targets {
			if t != nil && t.Provider != nil && t.Provider.Semantics != outcome.Stateless {
				e.add("%s stage %q: pick: hedged needs stateless targets (%s is %s)", where, st.Spec.Name, t.Name, t.Provider.Semantics)
			}
		}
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

// PriorityRank orders priority levels: batch < standard < critical (0 for
// anything else).
func PriorityRank(p string) int {
	switch p {
	case "batch":
		return 1
	case "standard":
		return 2
	case "critical":
		return 3
	}
	return 0
}

var hostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,252}[a-z0-9])?(:[0-9]{1,5})?$`)

// TierValue is the upstream tier for level on t: the target's value, then
// the provider's, then the dialect's ("" sends nothing).
func (t *CTarget) TierValue(level string) string {
	if v, ok := t.Spec.PriorityValues[level]; ok {
		return v
	}
	if v, ok := t.Provider.Spec.PriorityValues[level]; ok {
		return v
	}
	if d := t.Provider.Dialect; d != nil && d.Priority != nil {
		return d.Priority.Values[level]
	}
	return ""
}

func isSensitiveHeader(h string) bool {
	switch strings.ToLower(h) {
	case "authorization", "x-api-key", "x-goog-api-key", "api-key", "proxy-authorization", "cookie":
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
	if len(o.RampSteps) > 0 {
		out.RampSteps = append([]int(nil), o.RampSteps...)
	}
	if o.RampOff {
		out.RampSteps = nil
	}
	if o.RampStepMS > 0 {
		out.RampStepMS = o.RampStepMS
	}
	if o.RampMinSamples > 0 {
		out.RampMinSamples = o.RampMinSamples
	}
	if o.RampMaxFailRatio > 0 {
		out.RampMaxFailRatio = o.RampMaxFailRatio
	}
	if o.State != "" {
		out.State = o.State
	}
	if o.Scope != "" {
		out.Scope = o.Scope
	}
	if o.CountOn != nil {
		out.CountOn = append([]string{}, o.CountOn...)
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

func parseClock(s string) (int, bool) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		if strings.TrimSpace(s) == "24:00" {
			return 24 * 60, true
		}
		return 0, false
	}
	return t.Hour()*60 + t.Minute(), true
}

func compileSchedule(e *errs, where string, s Schedule, stages []*CStage) *CSchedule {
	out := &CSchedule{Name: s.Name, Stage: s.Stage, Weights: s.Weights, Days: map[time.Weekday]bool{}}
	if s.Name == "" {
		e.add("%s: name is required", where)
	}
	tz := s.TZ
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		e.add("%s: unknown tz %q", where, s.TZ)
		loc = time.UTC
	}
	out.Loc = loc
	for _, part := range strings.Split(s.Busy, ",") {
		from, to, ok := strings.Cut(part, "-")
		a, ok1 := parseClock(from)
		b, ok2 := parseClock(to)
		if !ok || !ok1 || !ok2 || a >= 24*60 {
			e.add("%s: busy must be HH:MM-HH:MM[,HH:MM-HH:MM...], got %q", where, s.Busy)
			continue
		}
		if b == 24*60 {
			b = 0
		}
		out.Windows = append(out.Windows, [2]int{a, b})
	}
	for _, d := range s.Days {
		wd, ok := weekdays[strings.ToLower(d)]
		if !ok {
			e.add("%s: unknown day %q (use mon..sun)", where, d)
		}
		out.Days[wd] = true
	}
	if len(stages) == 0 {
		e.add("%s: no stage named %q in the scene's chains", where, s.Stage)
	}
	if len(s.Weights) == 0 {
		e.add("%s: weights are required", where)
	}
	for _, st := range stages {
		names := map[string]bool{}
		for _, c := range st.Candidates {
			names[c.Target.Name] = true
		}
		total := 0
		for t, w := range s.Weights {
			if !names[t] {
				e.add("%s: %q is not a candidate of stage %q", where, t, s.Stage)
			}
			if w < 0 || w > 10000 {
				e.add("%s: weight for %q out of range", where, t)
			}
			total += w
		}
		for _, c := range st.Candidates {
			if _, ok := s.Weights[c.Target.Name]; !ok {
				total += c.Weight
			}
		}
		modulus := 100
		if st.Hash != nil && st.Hash.Modulus > 0 {
			modulus = st.Hash.Modulus
		}
		if (st.Pick == "lane" || st.DefaultTarget != nil) && total > modulus {
			e.add("%s: weights sum %d exceeds %d in stage %q", where, total, modulus, s.Stage)
		}
		if st.Pick == "lane" && st.DefaultTarget == nil && !st.DefaultSkip && total < modulus {
			e.add("%s: lane weights sum below %d without default in stage %q", where, modulus, s.Stage)
		}
		if (st.Pick == "weighted" || st.Pick == "hedged") && total == 0 {
			e.add("%s: all weights are zero in stage %q", where, s.Stage)
		}
	}
	return out
}

func validateBreaker(e *errs, where string, b BreakerConfig) {
	if b.State != "local" && b.State != "shared" {
		e.add("%s: breaker state must be local or shared", where)
	}
	switch b.Scope {
	case "", ScopeTarget, ScopeProvider, ScopeTargetScene:
	default:
		e.add("%s: breaker scope must be target, provider or target_scene", where)
	}
	if b.CountOn != nil && len(b.CountOn) == 0 {
		e.add("%s: breaker count_on must list at least one outcome (omit it to count every failure)", where)
	}
	for _, n := range b.CountOn {
		if !outcome.CountsFailure(outcome.Class(n)) {
			e.add("%s: breaker count_on: %q is not an outcome that counts as a failure", where, n)
		}
	}
	prev := 0
	for _, s := range b.RampSteps {
		if s <= prev || s > 100 {
			e.add("%s: ramp_steps must increase within (0, 100]", where)
			break
		}
		prev = s
	}
	if b.RampMaxFailRatio <= 0 || b.RampMaxFailRatio >= 1 || b.OpenRatio <= 0 || b.OpenRatio > 1 {
		e.add("%s: breaker ratios must be in (0, 1)", where)
	}
}

// Equal reports whether two breaker configurations are identical.
func (b BreakerConfig) Equal(o BreakerConfig) bool { return reflect.DeepEqual(b, o) }

// validCredentialRef accepts references, never inline values.
func validCredentialRef(ref string) bool {
	switch {
	case strings.HasPrefix(ref, "secret://"):
		return secrets.ValidID(strings.TrimPrefix(ref, "secret://"))
	case strings.HasPrefix(ref, "env://"):
		return len(ref) > len("env://")
	case strings.HasPrefix(ref, "file://"):
		return len(ref) > len("file://")
	}
	return false
}

// SecretIDs lists the managed secrets a snapshot references, sorted.
func (s *Snapshot) SecretIDs() []string {
	seen := map[string]bool{}
	var ids []string
	add := func(ref string) {
		if id, ok := strings.CutPrefix(ref, "secret://"); ok && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, p := range s.Providers {
		for _, c := range p.Spec.Credentials {
			add(c.Ref)
		}
	}
	for _, os := range s.ObjectStores {
		add(os.Spec.AccessKey.Ref)
		add(os.Spec.SecretKey.Ref)
	}
	for _, p := range s.Preprocessors {
		for _, b := range p.Spec.Backends {
			if b.Credential != nil {
				add(b.Credential.Ref)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

var tagPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9:._/-]{0,63}$`)

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Tags returns a target's own tags plus its provider's.
func (t *CTarget) Tags() []string {
	return append(append([]string(nil), t.Provider.Spec.Tags...), t.Spec.Tags...)
}

// Matches reports whether t satisfies sel.
func (sel *Selector) Matches(t *CTarget) bool {
	status := sel.Status
	if len(status) == 0 {
		status = []string{StatusEnabled, StatusCanary}
	}
	if !containsStr(status, t.Provider.Status) {
		return false
	}
	if len(sel.Providers) > 0 && !containsStr(sel.Providers, t.Provider.Name) {
		return false
	}
	if len(sel.Model) > 0 {
		ok := false
		for _, g := range sel.Model {
			if m, _ := path.Match(g, t.Spec.Model); m {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	tags := t.Tags()
	for _, want := range sel.Tags {
		if !containsStr(tags, want) {
			return false
		}
	}
	return true
}

// expandSelector turns a stage selector into candidates, sorted by priority
// then name, with the canary share capped within each priority group.
func expandSelector(e *errs, where string, snap *Snapshot, st Stage, explicit map[string]bool) []CCandidate {
	sel := st.Select
	for _, g := range sel.Model {
		if _, err := path.Match(g, ""); err != nil {
			e.add("%s: select model %q is not a valid glob", where, g)
		}
	}
	for _, s := range sel.Status {
		if !containsStr(Statuses, s) {
			e.add("%s: select status %q unknown", where, s)
		}
		if s == StatusTesting || s == StatusDisabled || s == StatusShadow {
			e.add("%s: select status %q does not receive live traffic", where, s)
		}
	}
	for _, p := range sel.Providers {
		if snap.Providers[p] == nil {
			e.add("%s: select provider %q unknown", where, p)
		}
	}
	for name, w := range st.Weights {
		if snap.Targets[name] == nil {
			e.add("%s: weights: unknown target %q", where, name)
		}
		if w < 0 || w > 10000 {
			e.add("%s: weights: %q out of range", where, name)
		}
	}
	names := make([]string, 0, len(snap.Targets))
	for name := range snap.Targets {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []CCandidate
	for _, name := range names {
		t := snap.Targets[name]
		if explicit[name] || !sel.Matches(t) {
			continue
		}
		w := t.Provider.Spec.Weight
		if ov, ok := st.Weights[name]; ok {
			w = ov
		}
		if w == 0 {
			w = 1
		}
		out = append(out, CCandidate{Target: t, Weight: w, Priority: t.Provider.Spec.Priority, Selected: true})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority > out[j].Priority })
	capCanary(out, snap.Defaults.CanaryMaxPercent)
	return out
}

// capCanary scales canary weights so that, within each priority group, they
// hold at most pct percent of the group's weight. Weights are scaled up by
// 100 first to keep precision.
func capCanary(cands []CCandidate, pct float64) {
	for i := 0; i < len(cands); {
		j := i
		for j < len(cands) && cands[j].Priority == cands[i].Priority {
			j++
		}
		group := cands[i:j]
		var normal, canary int
		for _, c := range group {
			if c.Target.Provider.Status == StatusCanary {
				canary += c.Weight
			} else {
				normal += c.Weight
			}
		}
		if canary > 0 && normal > 0 && float64(canary)/float64(canary+normal)*100 > pct {
			// Target canary total C' with C'/(C'+N) = pct/100.
			budget := pct / (100 - pct) * float64(normal*100)
			for k := range group {
				if group[k].Target.Provider.Status == StatusCanary {
					w := int(budget * float64(group[k].Weight) / float64(canary))
					if w < 1 {
						w = 1
					}
					group[k].Weight = w
				} else {
					group[k].Weight *= 100
				}
			}
		}
		i = j
	}
}

// maxPromptBytes bounds one prompt text; releases live in etcd.
const maxPromptBytes = 64 << 10
