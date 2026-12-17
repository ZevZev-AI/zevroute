// Package config defines the ZevRoute release document, its strict decoder,
// semantic validation and compilation into an immutable routing snapshot.
package config

import "encoding/json"

// SchemaVersion is the only document schema this build understands. A release
// with any other value is rejected as a whole.
const SchemaVersion = 1

// Document is one immutable release: the complete routing configuration.
type Document struct {
	SchemaVersion int                 `json:"schema_version"`
	Defaults      Defaults            `json:"defaults,omitempty"`
	Providers     map[string]Provider `json:"providers"`
	Targets       map[string]Target   `json:"targets"`
	Chains        map[string][]Stage  `json:"chains,omitempty"`
	Scenes        map[string]Scene    `json:"scenes"`
}

// Defaults apply wherever a scene, stage or provider leaves a field unset.
type Defaults struct {
	MinStartMS      int            `json:"min_start_ms,omitempty"`
	MaxReserveRatio float64        `json:"max_reserve_ratio,omitempty"`
	Breaker         *BreakerConfig `json:"breaker,omitempty"`
}

// Provider is a reachable upstream endpoint plus its protocol and credentials.
type Provider struct {
	Dialect         string            `json:"dialect"`
	BaseURL         string            `json:"base_url"`
	Credentials     []CredentialRef   `json:"credentials,omitempty"`
	FaultDomain     string            `json:"fault_domain,omitempty"`
	SubmitSemantics string            `json:"submit_semantics,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Limits          Limits            `json:"limits,omitempty"`
	Breaker         *BreakerConfig    `json:"breaker,omitempty"`
}

// CredentialRef points at a secret; the value never appears in a release.
type CredentialRef struct {
	Ref    string `json:"ref"`
	Alias  string `json:"alias,omitempty"`
	Weight int    `json:"weight,omitempty"`
}

// Limits bound how much traffic one provider receives.
type Limits struct {
	MaxConcurrency int          `json:"max_concurrency,omitempty"`
	WindowQuota    *WindowQuota `json:"window_quota,omitempty"`
}

// WindowQuota caps requests per fixed UTC-aligned window. Scope "provider"
// (default) shares one counter across scenes; "provider_scene" gives each
// scene its own counter on this provider.
type WindowQuota struct {
	Requests int    `json:"requests"`
	WindowMS int    `json:"window_ms"`
	Scope    string `json:"scope,omitempty"`
}

// BreakerConfig tunes the unified circuit breaker. Zero fields use defaults.
type BreakerConfig struct {
	WindowMS      int     `json:"window_ms,omitempty"`
	MinSamples    int     `json:"min_samples,omitempty"`
	OpenRatio     float64 `json:"open_ratio,omitempty"`
	FastTripCount int     `json:"fast_trip_count,omitempty"`
	FastTripMS    int     `json:"fast_trip_window_ms,omitempty"`
	CooldownMS    int     `json:"cooldown_ms,omitempty"`
	MaxCooldownMS int     `json:"max_cooldown_ms,omitempty"`
	Disabled      bool    `json:"disabled,omitempty"`
	// RampSteps are the traffic shares (percent) an adaptive candidate gets
	// after recovery, e.g. [5, 10, 25, 50, 100]; ramp_off skips the ramp and
	// a recovered breaker closes directly.
	RampSteps        []int   `json:"ramp_steps,omitempty"`
	RampOff          bool    `json:"ramp_off,omitempty"`
	RampStepMS       int     `json:"ramp_step_ms,omitempty"`
	RampMinSamples   int     `json:"ramp_min_samples,omitempty"`
	RampMaxFailRatio float64 `json:"ramp_max_fail_ratio,omitempty"`
	// State "local" (default) keeps the breaker in process; "shared" also
	// keeps a cluster-wide breaker in the StateStore.
	State string `json:"state,omitempty"`
}

// Target is provider × upstream model × capabilities.
type Target struct {
	Provider     string              `json:"provider"`
	Model        string              `json:"model"`
	Capabilities Capabilities        `json:"capabilities,omitempty"`
	Native       map[string][]string `json:"native,omitempty"`
	Headers      map[string]string   `json:"headers,omitempty"`
}

// Capabilities describe what a target can serve; used for eligibility.
type Capabilities struct {
	Modalities []string `json:"modalities,omitempty"`
	JSON       bool     `json:"json,omitempty"`
	Tools      bool     `json:"tools,omitempty"`
	NoStream   bool     `json:"no_stream,omitempty"`
}

// Scene is the routing key: one declarative business policy.
type Scene struct {
	BudgetMS        int        `json:"budget_ms"`
	Priority        string     `json:"priority,omitempty"`
	Replay          string     `json:"replay,omitempty"`
	MaxConcurrency  int        `json:"max_concurrency,omitempty"`
	Callers         []string   `json:"callers,omitempty"`
	Contract        Contract   `json:"contract,omitempty"`
	Salt            string     `json:"salt,omitempty"`
	RoutingKey      string     `json:"routing_key,omitempty"`
	Hash            *Hash      `json:"hash,omitempty"`
	OnContentFilter string     `json:"on_content_filter,omitempty"`
	OnExhausted     *Exhausted `json:"on_exhausted,omitempty"`
	Rules           []Rule     `json:"rules,omitempty"`
	Chain           []Stage    `json:"chain,omitempty"`
	ChainRef        string     `json:"chain_ref,omitempty"`
	Schedules       []Schedule `json:"schedules,omitempty"`
	Variants        []Variant  `json:"variants,omitempty"`
}

// Schedule overrides candidate weights of a stage during busy hours.
// Outside the windows the declared weights apply.
type Schedule struct {
	Name    string         `json:"name"`
	TZ      string         `json:"tz,omitempty"`
	Busy    string         `json:"busy"`
	Days    []string       `json:"days,omitempty"`
	Stage   string         `json:"stage"`
	Weights map[string]int `json:"weights"`
}

// Variant sends a stable percentage of the scene's default-chain traffic to
// another chain (canary, A/B).
type Variant struct {
	Name     string  `json:"name"`
	Percent  float64 `json:"percent"`
	ChainRef string  `json:"chain_ref"`
}

// Contract constrains requests and responses of a scene.
type Contract struct {
	Modalities []string `json:"modalities,omitempty"`
	JSONOutput bool     `json:"json_output,omitempty"`
}

// Rule selects a different chain or overrides fields for matching requests.
// The first matching rule wins.
type Rule struct {
	Name     string    `json:"name"`
	Match    Match     `json:"match"`
	ChainRef string    `json:"chain_ref,omitempty"`
	Override *Override `json:"override,omitempty"`
}

// Match dimensions are ANDed; values inside one dimension are ORed.
type Match struct {
	Model      []string            `json:"model,omitempty"`
	Caller     []string            `json:"caller,omitempty"`
	Modalities []string            `json:"modalities,omitempty"`
	Stream     *bool               `json:"stream,omitempty"`
	Native     map[string][]string `json:"native,omitempty"`
}

// Override replaces individual scene fields; it never deep-merges.
type Override struct {
	BudgetMS    int        `json:"budget_ms,omitempty"`
	Priority    string     `json:"priority,omitempty"`
	Replay      string     `json:"replay,omitempty"`
	OnExhausted *Exhausted `json:"on_exhausted,omitempty"`
}

// Hash selects the bucketing algorithm.
type Hash struct {
	Mode    string `json:"mode,omitempty"`
	Input   string `json:"input,omitempty"`
	Modulus int    `json:"modulus,omitempty"`
}

// Exhausted is the scene's terminal fallback when every stage failed.
type Exhausted struct {
	Action string          `json:"action"`
	Status int             `json:"status,omitempty"`
	Body   json.RawMessage `json:"body,omitempty"`
}

// Stage is a group of interchangeable candidates.
type Stage struct {
	Name                 string      `json:"name"`
	Pick                 string      `json:"pick,omitempty"`
	Candidates           []Candidate `json:"candidates"`
	Default              string      `json:"default,omitempty"`
	Hash                 *Hash       `json:"hash,omitempty"`
	AttemptTimeoutMS     int         `json:"attempt_timeout_ms,omitempty"`
	TTFTTimeoutMS        int         `json:"ttft_timeout_ms,omitempty"`
	MinStartMS           int         `json:"min_start_ms,omitempty"`
	GuaranteeMS          int         `json:"guarantee_ms,omitempty"`
	MaxAttempts          int         `json:"max_attempts,omitempty"`
	MaxAttemptsPerTarget int         `json:"max_attempts_per_target,omitempty"`
	RetryOn              []string    `json:"retry_on,omitempty"`
	EnterOn              []string    `json:"enter_on,omitempty"`
}

// Candidate is one weighted option inside a stage.
type Candidate struct {
	Target   string             `json:"target"`
	Weight   int                `json:"weight,omitempty"`
	Fallback *CandidateFallback `json:"fallback,omitempty"`
	// Adaptive scales the candidate's share by its breaker's ramp factor.
	Adaptive bool `json:"adaptive,omitempty"`
	// Spillover receives the share this candidate gives up (breaker open
	// or ramping). Without it the share goes to the other candidates.
	Spillover string `json:"spillover,omitempty"`
}

// CandidateFallback narrows when a failure of this candidate may fall through.
// HTTPStatus nil means "decide by outcome class"; an empty list means no HTTP
// error falls through.
type CandidateFallback struct {
	OnTimeout  *bool  `json:"on_timeout,omitempty"`
	HTTPStatus *[]int `json:"http_status,omitempty"`
	OnOther    *bool  `json:"on_other,omitempty"`
	ReserveMS  *int   `json:"reserve_ms,omitempty"`
}
