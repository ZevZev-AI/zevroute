// Package config defines the ZevRoute release document, its strict decoder,
// semantic validation and compilation into an immutable routing snapshot.
package config

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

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
	// Dialects add to or override the built-in dialect catalog by name.
	Dialects map[string]Dialect `json:"dialects,omitempty"`
	// Prompts are named prompt texts that scenes use in prompt_variants.
	// They travel with the release, so they are validated and diffed.
	Prompts map[string]string `json:"prompts,omitempty"`
	// Preprocessors prepare requests before they are sent (design §8.3).
	Preprocessors map[string]Preprocessor `json:"preprocessors,omitempty"`
	// ObjectStores are where preprocessors put media for upstreams to read.
	ObjectStores map[string]ObjectStore `json:"object_stores,omitempty"`
	// Plugins are sandboxed WebAssembly modules dialects can use (§2.8).
	Plugins map[string]Plugin `json:"plugins,omitempty"`
	// ModelRules say, per requested model, which targets may serve it; they
	// bound every scene's candidates (design §2.7). The first rule whose
	// model glob matches applies.
	ModelRules []ModelRule `json:"model_rules,omitempty"`
	// UnknownModel bounds requests naming a model no rule matches.
	UnknownModel *ModelScope `json:"unknown_model,omitempty"`
}

// ModelRule limits a model (a glob on the requested model, compared in
// lower case) to the targets listed.
type ModelRule struct {
	Model string `json:"model"`
	ModelScope
}

// ModelScope lists targets by name or glob on the name.
type ModelScope struct {
	Targets []string `json:"targets"`
}

// Preprocessor is a named pipeline; kind media downloads, re-hosts, signs
// or inlines the media a request references.
type Preprocessor struct {
	// Kind is media (fetch and re-host media) or text (redact, trim).
	Kind     string        `json:"kind"`
	Backends []PreBackend  `json:"backends,omitempty"`
	Overflow []PreOverflow `json:"overflow,omitempty"`
	// Store names the object store for signed_https and object_uri output.
	Store string `json:"store,omitempty"`
	// SignedTTLMS is the lifetime of signed URLs (default 3600000).
	SignedTTLMS int         `json:"signed_ttl_ms,omitempty"`
	Limits      MediaLimits `json:"limits,omitempty"`
	// Redact and Trim configure a text preprocessor.
	Redact *RedactSpec `json:"redact,omitempty"`
	Trim   *TrimSpec   `json:"trim,omitempty"`
}

// RedactSpec masks sensitive text before it leaves for a target.
type RedactSpec struct {
	// Builtins: email, phone, cn_id, card, ipv4, secret_key.
	Builtins []string        `json:"builtins,omitempty"`
	Patterns []RedactPattern `json:"patterns,omitempty"`
	// Replacement may use {name}; default "[{name}]".
	Replacement string `json:"replacement,omitempty"`
	// Roles whose messages are redacted (default: all of system, developer,
	// user, assistant and tool).
	Roles []string `json:"roles,omitempty"`
}

// RedactPattern is a named RE2 expression.
type RedactPattern struct {
	Name  string `json:"name"`
	Regex string `json:"regex"`
}

// TrimSpec drops the oldest conversation turns to fit a size budget.
type TrimSpec struct {
	// MaxChars bounds the text of all messages (a token budget proxy).
	MaxChars int `json:"max_chars"`
	// KeepLast non-system messages are never dropped (default 1).
	KeepLast int `json:"keep_last,omitempty"`
}

// PreBackend runs a pipeline: local (in process) or remote (an HTTP
// preparation service, see docs).
type PreBackend struct {
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"` // local (default) or remote
	// Weight defaults to 1; 0 makes the backend an overflow target only.
	Weight         *int           `json:"weight,omitempty"`
	MaxConcurrency int            `json:"max_concurrency,omitempty"`
	URL            string         `json:"url,omitempty"`
	Credential     *CredentialRef `json:"credential,omitempty"`
}

// PreOverflow moves a request to another backend, once, when From refuses
// it: admission_full (local backend at max_concurrency), http_429 or
// unavailable (remote backend).
type PreOverflow struct {
	From string   `json:"from"`
	When []string `json:"when"`
	To   string   `json:"to"`
}

// MediaLimits bound what the media preprocessor fetches.
type MediaLimits struct {
	MaxAssetBytes ByteSize `json:"max_asset_bytes,omitempty"` // default 50MiB
	MaxBatchBytes ByteSize `json:"max_batch_bytes,omitempty"` // default 200MiB
	// StreamOverBytes: downloaded media larger than this is spooled to disk
	// and streamed into the upstream request body or object store instead
	// of held in memory (default 1MiB; needs the gateway's media spool).
	StreamOverBytes ByteSize `json:"stream_over_bytes,omitempty"`
	// AllowedHosts restricts downloads to these hosts (globs); empty allows
	// any public host.
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
	// AllowPrivate permits private, loopback and link-local addresses.
	// Off by default: callers must not reach internal services this way.
	AllowPrivate bool `json:"allow_private,omitempty"`
	// ProbeSize "range" asks each http(s) asset's size with a one-byte
	// ranged GET before anything is downloaded or sent; an asset (or batch)
	// over the limits ends the request with media_too_large. Unknown sizes
	// go ahead.
	ProbeSize string `json:"probe_size,omitempty"`
	// RehostHosts, when set, limits re-hosting to these exact hosts; other
	// http(s) assets are sent as given (on_unlisted: original, default) or
	// fail the pipeline (on_unlisted: reject). Data URLs are always
	// prepared.
	RehostHosts []string `json:"rehost_hosts,omitempty"`
	OnUnlisted  string   `json:"on_unlisted,omitempty"`
	// MaxTimeoutMS caps targets' preprocess timeout_ms by output mode.
	MaxTimeoutMS map[string]int `json:"max_timeout_ms,omitempty"`
}

// ObjectStore is an S3-compatible bucket (S3, MinIO, R2, GCS
// interoperability, OSS and others).
type ObjectStore struct {
	Kind      string        `json:"kind"` // s3
	Endpoint  string        `json:"endpoint"`
	Region    string        `json:"region,omitempty"`
	Bucket    string        `json:"bucket"`
	Prefix    string        `json:"prefix,omitempty"`
	PathStyle bool          `json:"path_style,omitempty"`
	AccessKey CredentialRef `json:"access_key"`
	SecretKey CredentialRef `json:"secret_key"`
	// URIPrefix forms object_uri output (default s3://<bucket>/), e.g.
	// gs://<bucket>/ when the bucket is GCS used through interoperability.
	URIPrefix string `json:"uri_prefix,omitempty"`
	// PublicBaseURL forms public_https output: an https URL (a public
	// bucket or a CDN in front of it) the object key is appended to.
	PublicBaseURL string `json:"public_base_url,omitempty"`
}

// TargetPreprocess runs a pipeline for one target.
type TargetPreprocess struct {
	Pipeline string `json:"pipeline,omitempty"`
	// Pipelines run in order (e.g. [redact-pii, media]); exclusive with
	// Pipeline. At most one may be a media pipeline.
	Pipelines []string `json:"pipelines,omitempty"`
	// Output: inline_base64, signed_https or object_uri (media pipelines).
	Output    string `json:"output,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
	// OnFailure: skip_target (default) or original_refs (send the caller's
	// references unchanged).
	OnFailure string `json:"on_failure,omitempty"`
	// OriginalRefsHosts, when set, allows the original_refs fallback only
	// when every http(s) reference is https on one of these exact hosts.
	OriginalRefsHosts []string `json:"original_refs_hosts,omitempty"`
}

// Preprocess outputs and failure modes.
const (
	OutputInline      = "inline_base64"
	OutputSigned      = "signed_https"
	OutputObjectURI   = "object_uri"
	OutputPublic      = "public_https"
	OnFailureSkip     = "skip_target"
	OnFailureOriginal = "original_refs"
)

// ByteSize is a size in bytes, written as a number or with a unit
// (KiB, MiB, GiB, KB, MB, GB).
type ByteSize int64

// UnmarshalJSON implements json.Unmarshaler.
func (b *ByteSize) UnmarshalJSON(data []byte) error {
	var n int64
	if err := json.Unmarshal(data, &n); err == nil {
		*b = ByteSize(n)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("want a byte size")
	}
	units := []struct {
		suffix string
		mult   int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000}, {"B", 1}}
	for _, u := range units {
		if num, ok := strings.CutSuffix(strings.TrimSpace(s), u.suffix); ok {
			v, err := strconv.ParseInt(strings.TrimSpace(num), 10, 64)
			if err != nil || v < 0 {
				return fmt.Errorf("invalid byte size %q", s)
			}
			*b = ByteSize(v * u.mult)
			return nil
		}
	}
	return fmt.Errorf("invalid byte size %q", s)
}

// Defaults apply wherever a scene, stage or provider leaves a field unset.
type Defaults struct {
	MinStartMS      int     `json:"min_start_ms,omitempty"`
	MaxReserveRatio float64 `json:"max_reserve_ratio,omitempty"`
	// CanaryMaxPercent caps the share canary providers get in a selector
	// pool (default 5).
	CanaryMaxPercent float64        `json:"canary_max_percent,omitempty"`
	Breaker          *BreakerConfig `json:"breaker,omitempty"`
}

// Provider is a reachable upstream endpoint plus its protocol and credentials.
type Provider struct {
	Dialect         string            `json:"dialect"`
	DialectVars     map[string]string `json:"dialect_vars,omitempty"`
	BaseURL         string            `json:"base_url"`
	Credentials     []CredentialRef   `json:"credentials,omitempty"`
	FaultDomain     string            `json:"fault_domain,omitempty"`
	SubmitSemantics string            `json:"submit_semantics,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Limits          Limits            `json:"limits,omitempty"`
	Breaker         *BreakerConfig    `json:"breaker,omitempty"`
	// Status is the onboarding lifecycle: testing, shadow, canary, enabled
	// (default) or disabled. Only canary and enabled receive traffic.
	Status string `json:"status,omitempty"`
	// Tags let stage selectors pick this provider's targets up.
	Tags []string `json:"tags,omitempty"`
	// Priority and Weight apply when a selector brings the provider's
	// targets into a stage: higher priority is tried first, equal priority
	// splits by weight.
	Priority int `json:"priority,omitempty"`
	Weight   int `json:"weight,omitempty"`
	// KeyAutoDisable tunes when a key that keeps failing authentication is
	// disabled until an operator restores it (design §2.9.5).
	KeyAutoDisable *KeyAutoDisable `json:"key_auto_disable,omitempty"`
	// KeyBaseURLHosts lets a credential carry its own address: a secret of
	// the form {"key": "...", "base_url": "https://..."} sends requests
	// made with that key to base_url, whose host must be base_url's own or
	// one of these. Without the list a credential is always a plain value.
	KeyBaseURLHosts []string `json:"key_base_url_hosts,omitempty"`
	// PriorityValues map priority levels (critical, standard, batch) to the
	// upstream's tier values, over the dialect's priority.values.
	PriorityValues map[string]string `json:"priority_values,omitempty"`
}

// KeyAutoDisable: a key is disabled after Failures consecutive
// upstream_auth results (401/403, exhausted balance) with no success in
// between, each within WindowMS after the key's cooldown from the previous
// one ended. Off turns it off.
type KeyAutoDisable struct {
	Failures int  `json:"failures,omitempty"`  // default 5
	WindowMS int  `json:"window_ms,omitempty"` // default 600000 (10 minutes)
	Off      bool `json:"off,omitempty"`
}

// Provider statuses.
const (
	StatusTesting  = "testing"
	StatusShadow   = "shadow"
	StatusCanary   = "canary"
	StatusEnabled  = "enabled"
	StatusDisabled = "disabled"
)

// Statuses lists every provider status.
var Statuses = []string{StatusTesting, StatusShadow, StatusCanary, StatusEnabled, StatusDisabled}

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
	// Scope is what one breaker covers: target (default), provider (every
	// target of the provider shares one) or target_scene (one per target
	// and scene).
	Scope string `json:"scope,omitempty"`
	// CountOn narrows the outcomes counted as failures to these (a subset
	// of the classes that count by default); others are neutral.
	CountOn []string `json:"count_on,omitempty"`
}

// Breaker scopes.
const (
	ScopeTarget      = "target"
	ScopeProvider    = "provider"
	ScopeTargetScene = "target_scene"
)

// Counts reports whether c is a failure sample for this breaker.
func (b BreakerConfig) Counts(c outcome.Class) bool {
	if !outcome.CountsFailure(c) {
		return false
	}
	if len(b.CountOn) == 0 {
		return true
	}
	for _, n := range b.CountOn {
		if outcome.Class(n) == c {
			return true
		}
	}
	return false
}

// Target is provider × upstream model × capabilities.
type Target struct {
	Provider     string              `json:"provider"`
	Model        string              `json:"model"`
	Capabilities Capabilities        `json:"capabilities,omitempty"`
	Native       map[string][]string `json:"native,omitempty"`
	Headers      map[string]string   `json:"headers,omitempty"`
	// Tags add to the provider's tags for selectors.
	Tags []string `json:"tags,omitempty"`
	// Preprocess runs a preprocessor before requests are sent here.
	Preprocess *TargetPreprocess `json:"preprocess,omitempty"`
	// Pricing estimates cost on the Dashboard (not billing).
	Pricing *Pricing `json:"pricing,omitempty"`
	// PriorityValues map priority levels to this target's tier values, over
	// the provider's and the dialect's (a provisioned-capacity target, say).
	PriorityValues map[string]string `json:"priority_values,omitempty"`
}

// Pricing is a target's price per million tokens.
type Pricing struct {
	InputPerMTok  float64 `json:"input_per_mtok"`
	OutputPerMTok float64 `json:"output_per_mtok"`
	// CachedInputPerMTok prices prompt tokens read from the upstream's
	// cache, CacheWritePerMTok those written to it (both default to the
	// input price).
	CachedInputPerMTok *float64 `json:"cached_input_per_mtok,omitempty"`
	CacheWritePerMTok  *float64 `json:"cache_write_per_mtok,omitempty"`
	// Currency labels the prices (default USD).
	Currency string `json:"currency,omitempty"`
}

// PriceOf is the price per million tokens of one zevroute_tokens_total
// direction, as a share of the input price for the cached parts: input
// counts every prompt token, so cached_input and cache_write carry the
// difference from the input price.
func (p *Pricing) PriceOf(direction string) float64 {
	switch direction {
	case "output":
		return p.OutputPerMTok
	case "cached_input":
		if p.CachedInputPerMTok != nil {
			return *p.CachedInputPerMTok - p.InputPerMTok
		}
		return 0
	case "cache_write":
		if p.CacheWritePerMTok != nil {
			return *p.CacheWritePerMTok - p.InputPerMTok
		}
		return 0
	}
	return p.InputPerMTok
}

// Capabilities describe what a target can serve; used for eligibility.
type Capabilities struct {
	Modalities []string `json:"modalities,omitempty"`
	JSON       bool     `json:"json,omitempty"`
	Tools      bool     `json:"tools,omitempty"`
	NoStream   bool     `json:"no_stream,omitempty"`
	// Embedding marks an embedding model: it serves only scenes whose
	// contract operation is embeddings.
	Embedding bool `json:"embedding,omitempty"`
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
	// MaxPeerHops caps how many times one request moves from one target to
	// another within a stage (same-target retries and hedges excluded);
	// nil is no limit, 0 never moves within a stage.
	MaxPeerHops *int       `json:"max_peer_hops,omitempty"`
	Rules       []Rule     `json:"rules,omitempty"`
	Chain       []Stage    `json:"chain,omitempty"`
	ChainRef    string     `json:"chain_ref,omitempty"`
	Schedules   []Schedule `json:"schedules,omitempty"`
	Variants    []Variant  `json:"variants,omitempty"`
	// PromptVariants rewrite the system prompt for specific targets, keyed
	// by target name: some channels need a different prompt to perform the
	// same task. Other targets get the caller's messages unchanged.
	PromptVariants map[string]PromptVariant `json:"prompt_variants,omitempty"`
	// Shadow samples requests and replays them against other targets for
	// comparison, without affecting the caller (design §7).
	Shadow []ShadowRule `json:"shadow,omitempty"`
	// ShadowGeneration changes when the comparison's meaning changes;
	// queued shadow jobs of another generation are dropped.
	ShadowGeneration int `json:"shadow_generation,omitempty"`
	// ContextCache caches the static part of prompts upstream (design §8.2).
	ContextCache *ContextCache `json:"context_cache,omitempty"`
	// Output checks answers against the caller's JSON Schema.
	Output *Output `json:"output,omitempty"`
	// Integrity rules flag successful answers that are not (an upstream
	// that ignored the media, say); they run after the dialect's own.
	Integrity []IntegrityRule `json:"integrity,omitempty"`
	// MaxPriority is the highest level a caller may ask for with
	// X-ZR-Priority (default: the scene's priority). Lower levels are
	// always allowed.
	MaxPriority string `json:"max_priority,omitempty"`
	// Response shapes what callers get back.
	Response *SceneResponse `json:"response,omitempty"`
}

// SceneResponse shapes responses of a scene.
type SceneResponse struct {
	// Model is the model name in response bodies: upstream (default, the
	// name the upstream answered with) or logical (the model the caller
	// asked for). X-ZR-Upstream-Model always carries the upstream name.
	Model string `json:"model,omitempty"`
}

// Response model modes.
const (
	ResponseModelUpstream = "upstream"
	ResponseModelLogical  = "logical"
)

// IntegrityRule turns a successful response into a failure when its CEL
// condition holds. Variables: usage (input, output, cached_input,
// cache_write), features (images, audios, videos, files, messages, stream,
// json, tools), target (name, provider, model) and response (status,
// headers).
type IntegrityRule struct {
	Name string `json:"name"`
	When string `json:"when"`
	// Outcome is invalid_output (default), unavailable or content_filtered.
	Outcome string `json:"outcome,omitempty"`
	// Detail is the attempt's reason (default: the rule's name).
	Detail string `json:"detail,omitempty"`
}

// Output configures output checks of a scene.
type Output struct {
	// Schema is off (default), observe (check and record) or enforce (a
	// mismatch is the schema_mismatch outcome and falls back).
	Schema string `json:"schema,omitempty"`
	// MaxErrors caps the failures recorded per check (default 3, max 20).
	MaxErrors int `json:"max_errors,omitempty"`
}

// ContextCache lets targets that support it reuse a cached prompt prefix.
// A failure anywhere falls back to sending the full prompt: the cache is
// never the reason a request fails.
type ContextCache struct {
	// Targets that use the cache; others always get the full prompt.
	Targets []string `json:"targets"`
	// Key: system (default) caches the system prompt; system_and_prefix also
	// caches the first N other messages, N from the request's
	// zr_cache_prefix field.
	Key string `json:"key,omitempty"`
	// TTLMS is the lifetime of explicit caches (default 3600000).
	TTLMS int `json:"ttl_ms,omitempty"`
	// RefreshBeforeMS recreates an explicit cache this long before it
	// expires (default 300000).
	RefreshBeforeMS int `json:"refresh_before_ms,omitempty"`
	// MinTokens skips prompts too short to be worth caching (estimated at
	// four characters per token; default 1024).
	MinTokens int `json:"min_tokens,omitempty"`
}

// Context cache keys.
const (
	CacheKeySystem          = "system"
	CacheKeySystemAndPrefix = "system_and_prefix"
)

// ShadowRule sends a sample of a scene's requests to one more target.
type ShadowRule struct {
	Name    string  `json:"name"`
	Target  string  `json:"target"`
	Percent float64 `json:"percent"`
	// TimeoutMS bounds the shadow call (default 30000).
	TimeoutMS int `json:"timeout_ms,omitempty"`
	// Delivery: inline (default; in-process bounded queue) or durable
	// (an external queue consumed by zevroute shadow-worker).
	Delivery string `json:"delivery,omitempty"`
	// Mode (inline only): after (default) starts the shadow call when the
	// primary request has finished; concurrent starts both together, for
	// long requests where waiting would exhaust the window.
	Mode string `json:"mode,omitempty"`
	// Enqueue (durable only): after_primary (default) or before_primary,
	// for primaries that may use up the whole budget.
	Enqueue string `json:"enqueue,omitempty"`
	// ExcludeIfPrimary skips the sample when the primary was served by the
	// shadow target itself.
	ExcludeIfPrimary bool `json:"exclude_if_primary,omitempty"`
	// Hash overrides the sampling hash (compat for a source system's
	// sampling); the default is an independent shadow bucket.
	Hash *Hash `json:"hash,omitempty"`
	// Compare adds comparisons of the two outputs beyond success, length
	// and JSON validity. The primary's output then travels with the job
	// (into the durable queue too).
	Compare *ShadowCompare `json:"compare,omitempty"`
}

// ShadowCompare configures output comparisons for samples where both
// sides succeeded.
type ShadowCompare struct {
	// Fields are JSON paths into the outputs parsed as JSON (a ```json
	// fence is tolerated); each is counted as match, mismatch, missing or
	// not_json. At most 16.
	Fields []string `json:"fields,omitempty"`
	// Similarity embeds both outputs with an embedding target and records
	// their cosine similarity.
	Similarity *ShadowSimilarity `json:"similarity,omitempty"`
}

// ShadowSimilarity names the embedding target used for similarity.
type ShadowSimilarity struct {
	Target string `json:"target"`
	// MaxChars truncates each output before embedding (default 8000).
	MaxChars int `json:"max_chars,omitempty"`
	// TimeoutMS bounds the embedding call (default 10000).
	TimeoutMS int `json:"timeout_ms,omitempty"`
}

// Shadow delivery, mode and enqueue values.
const (
	ShadowInline        = "inline"
	ShadowDurable       = "durable"
	ShadowAfter         = "after"
	ShadowConcurrent    = "concurrent"
	ShadowAfterPrimary  = "after_primary"
	ShadowBeforePrimary = "before_primary"
)

// PromptVariant names a prompt from the document's prompts and how to apply
// it to the caller's system messages.
type PromptVariant struct {
	// Mode: replace_system (default) drops the caller's system messages and
	// puts the prompt first; prepend_system and append_system add the prompt
	// before or after them.
	Mode   string `json:"mode,omitempty"`
	Prompt string `json:"prompt"`
}

// Prompt variant modes.
const (
	PromptReplaceSystem = "replace_system"
	PromptPrependSystem = "prepend_system"
	PromptAppendSystem  = "append_system"
)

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
	// Operation is what the scene serves: chat (default, /v1/chat/completions)
	// or embeddings (/v1/embeddings).
	Operation string `json:"operation,omitempty"`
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
	Name       string      `json:"name"`
	Pick       string      `json:"pick,omitempty"`
	Candidates []Candidate `json:"candidates,omitempty"`
	// Select adds every matching target as a candidate at compile time.
	Select *Selector `json:"select,omitempty"`
	// Weights override selected candidates' weights by target name.
	Weights              map[string]int `json:"weights,omitempty"`
	Default              string         `json:"default,omitempty"`
	Hash                 *Hash          `json:"hash,omitempty"`
	AttemptTimeoutMS     int            `json:"attempt_timeout_ms,omitempty"`
	TTFTTimeoutMS        int            `json:"ttft_timeout_ms,omitempty"`
	MinStartMS           int            `json:"min_start_ms,omitempty"`
	GuaranteeMS          int            `json:"guarantee_ms,omitempty"`
	MaxAttempts          int            `json:"max_attempts,omitempty"`
	MaxAttemptsPerTarget int            `json:"max_attempts_per_target,omitempty"`
	RetryOn              []string       `json:"retry_on,omitempty"`
	EnterOn              []string       `json:"enter_on,omitempty"`
	// HedgeAfterMS (pick: hedged) starts a second candidate when the first
	// has not begun answering the caller after this long.
	HedgeAfterMS int `json:"hedge_after_ms,omitempty"`
	// HedgeMaxRatio caps hedged requests as a share of the stage's
	// requests on each instance (default 0.1).
	HedgeMaxRatio float64 `json:"hedge_max_ratio,omitempty"`
	// SpilloverMaxDepth is how many spillover hops a share may take
	// (default 1, max 4). Beyond the first hop, a spillover target that is
	// itself an adaptive candidate with a spillover keeps only its health
	// factor of what it receives and passes the rest on.
	SpilloverMaxDepth int `json:"spillover_max_depth,omitempty"`
}

// StringList accepts a single string or a list of strings.
type StringList []string

// UnmarshalJSON implements json.Unmarshaler.
func (l *StringList) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*l = StringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return fmt.Errorf("want a string or a list of strings")
	}
	*l = many
	return nil
}

// MarshalJSON writes a single value as a plain string.
func (l StringList) MarshalJSON() ([]byte, error) {
	if len(l) == 1 {
		return json.Marshal(l[0])
	}
	return json.Marshal([]string(l))
}

// Selector picks targets by model, tags and provider status.
type Selector struct {
	// Model globs on the target's model (any matches); a string or a list.
	Model StringList `json:"model,omitempty"`
	// Tags must all be present on the target or its provider.
	Tags []string `json:"tags,omitempty"`
	// Status defaults to [enabled, canary].
	Status []string `json:"status,omitempty"`
	// Providers restricts the selection to these providers.
	Providers []string `json:"providers,omitempty"`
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
	// MaxElapsedMS lets a failure move on to another candidate of the same
	// stage only when the failed attempt took at most this long; a slower
	// failure skips the rest of the stage (the next stage still decides by
	// its enter_on).
	MaxElapsedMS *int `json:"max_elapsed_ms,omitempty"`
}

// Dialect describes a vendor's differences from its protocol family as data
// (design §2.8): endpoint, auth, model naming, body mapping and error rules.
type Dialect struct {
	Description    string             `json:"description,omitempty"`
	Family         string             `json:"family,omitempty"`
	Extends        string             `json:"extends,omitempty"`
	Endpoint       *DialectEndpoint   `json:"endpoint,omitempty"`
	Auth           *DialectAuth       `json:"auth,omitempty"`
	Headers        map[string]string  `json:"headers,omitempty"`
	Vars           map[string]string  `json:"vars,omitempty"`
	Model          *DialectModel      `json:"model,omitempty"`
	Request        []mapping.OpSpec   `json:"request,omitempty"`
	Response       *DialectResponse   `json:"response,omitempty"`
	Errors         []DialectErrorRule `json:"errors,omitempty"`
	Integrity      []IntegrityRule    `json:"integrity,omitempty"`
	ModelsEndpoint *ModelsEndpoint    `json:"models_endpoint,omitempty"`
	Stream         *DialectStream     `json:"stream,omitempty"`
	// Plugin names a WebAssembly plugin for what the declarative fields
	// cannot express (signing, unusual envelopes, error classification).
	Plugin string `json:"plugin,omitempty"`
	// SchemaLowering rewrites the caller's response schema into what the
	// upstream accepts (openai and gemini families).
	SchemaLowering *SchemaLowering `json:"schema_lowering,omitempty"`
	// Priority carries the request's priority level upstream and reads the
	// traffic type the upstream served it with.
	Priority *DialectPriority `json:"priority,omitempty"`
}

// DialectPriority maps the request's priority level (critical, standard,
// batch) to the upstream's tier, sent as a header or a body field. Levels
// without a value send nothing.
type DialectPriority struct {
	Header string `json:"header,omitempty"`
	// Field is a body path such as $.service_tier.
	Field  string            `json:"field,omitempty"`
	Values map[string]string `json:"values,omitempty"`
	// TrafficHeader and TrafficField locate the traffic type the upstream
	// reports (a header; a body path, read on buffered responses only).
	TrafficHeader string `json:"traffic_header,omitempty"`
	TrafficField  string `json:"traffic_field,omitempty"`
}

// SchemaLowering rewrites the response schema sent upstream. Output is
// still checked against the caller's original schema.
type SchemaLowering struct {
	// Field (gemini family) is responseJsonSchema (default) or
	// responseSchema; a schema that still uses additionalProperties after
	// lowering always goes in responseJsonSchema.
	Field string `json:"field,omitempty"`
	// Ops are drop_unique_items, nullable_union, strip_null_enum and
	// numeric_enum_to_range.
	Ops []string `json:"ops,omitempty"`
	// DropKeywords are removed from every (sub)schema.
	DropKeywords []string `json:"drop_keywords,omitempty"`
}

// Plugin is a WebAssembly module, identified by the SHA-256 of its bytes.
// The bytes come from the release store (zrctl plugin push) unless URL
// names a file:// or https:// location; either way they must match SHA256.
type Plugin struct {
	SHA256 string `json:"sha256"`
	URL    string `json:"url,omitempty"`
	// MemoryMiB caps the module's linear memory (default 32, max 1024).
	MemoryMiB int `json:"memory_mib,omitempty"`
	// TimeoutMS bounds each hook call (default 200, max 10000).
	TimeoutMS int `json:"timeout_ms,omitempty"`
}

// DialectEndpoint overrides the family's request paths. Templates may use
// {model} and dialect vars.
type DialectEndpoint struct {
	Path       string `json:"path,omitempty"`
	StreamPath string `json:"stream_path,omitempty"`
	// EmbeddingsPath is where embedding requests go.
	EmbeddingsPath string `json:"embeddings_path,omitempty"`
	// EmbeddingsFormat (gemini family) is batch_embed (default,
	// batchEmbedContents) or predict (the cloud platform's :predict with
	// instances / predictions).
	EmbeddingsFormat string `json:"embeddings_format,omitempty"`
	// CachePath (gemini family) is where explicit context caches are
	// created (default /cachedContents next to the standard paths), and
	// CacheModel the model resource named in them (default models/{model}).
	CachePath  string `json:"cache_path,omitempty"`
	CacheModel string `json:"cache_model,omitempty"`
}

// Gemini embedding formats.
const (
	EmbedBatch   = "batch_embed"
	EmbedPredict = "predict"
)

// DialectStream describes how the upstream frames streamed responses.
type DialectStream struct {
	// Format is sse (default), ndjson (one JSON event per line) or
	// aws_eventstream (the binary event stream of AWS service APIs, each
	// event carrying a family event as JSON).
	Format string `json:"format,omitempty"`
	// Text, FinishReason, Usage and DoneWhen locate fields within each
	// streamed event; they are for the generic_json family, which streams
	// only when Text is set. Text is the incremental answer text (a list of
	// strings is joined); FinishReason is mapped through response.finish_map;
	// Usage holds cumulative token counts (the last value wins).
	Text         string      `json:"text,omitempty"`
	FinishReason string      `json:"finish_reason,omitempty"`
	Usage        *UsagePaths `json:"usage,omitempty"`
	// DoneWhen is a condition over the parsed event (`event`) marking the
	// last one, e.g. "event.done == true". Without it the stream ends at a
	// finish reason, or at EOF when no finish_reason path is declared.
	DoneWhen string `json:"done_when,omitempty"`
}

// Stream formats.
const (
	StreamSSE            = "sse"
	StreamNDJSON         = "ndjson"
	StreamAWSEventStream = "aws_eventstream"
)

// DialectAuth places the credential: bearer, header, query, basic or none;
// or, for service_account and client_credentials, exchanges it for a
// short-lived OAuth access token that the gateway caches and refreshes.
type DialectAuth struct {
	Type   string `json:"type"`
	Name   string `json:"name,omitempty"`
	Prefix string `json:"prefix,omitempty"`
	// TokenURL is the OAuth token endpoint; it may use dialect vars, e.g.
	// https://login.example.com/{tenant}/oauth2/v2.0/token. For
	// service_account it defaults to the key file's token_uri.
	TokenURL string `json:"token_url,omitempty"`
	// Scope is the space-separated scope requested with the token.
	Scope string `json:"scope,omitempty"`
	// Audience is sent as the audience parameter (client_credentials) or
	// the JWT aud claim (service_account, default: the token URL).
	Audience string `json:"audience,omitempty"`
	// ClientAuth places client_credentials' id and secret: body (default)
	// or basic.
	ClientAuth string `json:"client_auth,omitempty"`
	// Service and Region scope sigv4 signatures (e.g. bedrock, us-east-1);
	// both may use dialect vars.
	Service string `json:"service,omitempty"`
	Region  string `json:"region,omitempty"`
}

// AuthSigV4 signs each request with AWS Signature Version 4; the
// credential is {"access_key_id", "secret_access_key", "session_token"} or
// ACCESS_KEY:SECRET[:SESSION_TOKEN].
const AuthSigV4 = "sigv4"

// Token-exchanging auth types.
const (
	AuthServiceAccount    = "service_account"
	AuthClientCredentials = "client_credentials"
)

// Exchanges reports whether the credential is exchanged for a token.
func (a DialectAuth) Exchanges() bool {
	return a.Type == AuthServiceAccount || a.Type == AuthClientCredentials
}

// DialectModel rewrites the target model before sending: Map renames exact
// names, then Template applies (e.g. "vendor/{model}").
type DialectModel struct {
	Template string            `json:"template,omitempty"`
	Map      map[string]string `json:"map,omitempty"`
}

// DialectResponse reads extra fields from upstream responses.
type DialectResponse struct {
	Usage           *UsagePaths `json:"usage,omitempty"`
	RequestIDHeader string      `json:"request_id_header,omitempty"`
	// Text locates the answer text (generic_json family; required there).
	// A list of strings is joined.
	Text string `json:"text,omitempty"`
	// FinishReason locates the finish reason (generic_json family), mapped
	// through FinishMap to OpenAI values (stop, length, content_filter).
	FinishReason string            `json:"finish_reason,omitempty"`
	FinishMap    map[string]string `json:"finish_map,omitempty"`
}

// UsagePaths locate token counts in a buffered upstream response.
type UsagePaths struct {
	Input  string `json:"input,omitempty"`
	Output string `json:"output,omitempty"`
	// CachedInput locates prompt tokens served from the upstream's cache,
	// counted within input.
	CachedInput string `json:"cached_input,omitempty"`
}

// DialectErrorRule maps a response to an outcome; the first match wins and
// the family's built-in classification applies when none matches.
type DialectErrorRule struct {
	When             string `json:"when"`
	Outcome          string `json:"outcome"`
	Detail           string `json:"detail,omitempty"`
	RetryAfterHeader string `json:"retry_after_header,omitempty"`
	KeyCooldownMS    int    `json:"key_cooldown_ms,omitempty"`
	// On2xx also evaluates the rule on successful buffered responses.
	On2xx bool `json:"on_2xx,omitempty"`
}

// ModelsEndpoint lists upstream models for onboarding.
type ModelsEndpoint struct {
	Path        string `json:"path,omitempty"`
	List        string `json:"list,omitempty"`
	StripPrefix string `json:"strip_prefix,omitempty"`
	// Disabled turns off a models_endpoint inherited through extends.
	Disabled bool `json:"disabled,omitempty"`
}
