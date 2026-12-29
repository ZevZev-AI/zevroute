// Package probe runs the conformance probe for onboarding: it checks, item
// by item, the upstream behaviour the gateway relies on, through the same
// dialect and credential path real traffic uses.
package probe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// Item names one check.
type Item string

// Probe items.
const (
	Auth    Item = "auth"    // the key works; a wrong key maps to upstream_auth
	Chat    Item = "chat"    // non-streaming completion, usage parsed
	Stream  Item = "stream"  // streaming: first event, clean end, TTFT
	JSON    Item = "json"    // JSON output mode is honoured
	Tools   Item = "tools"   // a forced tool call comes back as tool_calls
	Invalid Item = "invalid" // an invalid parameter maps to request_invalid
	Latency Item = "latency" // small-sample P50 / P95
	Embed   Item = "embed"   // embedding models: one vector per input
	Image   Item = "image"   // a small inline image is accepted (targets declaring image)
	Audio   Item = "audio"   // a short inline WAV clip is accepted (targets declaring audio)
	Video   Item = "video"   // a one-second inline MP4 is accepted (targets declaring video)
	Native  Item = "native"  // each whitelisted native parameter is accepted
)

// DefaultItems run when none are chosen. Tools is opt-in.
var DefaultItems = []Item{Auth, Chat, Stream, JSON, Image, Audio, Video, Native, Invalid, Latency}

// AllItems lists every item.
var AllItems = []Item{Auth, Chat, Stream, JSON, Tools, Image, Audio, Video, Native, Invalid, Latency, Embed}

// mediaItems maps the multimodal items to the modality each checks.
var mediaItems = map[Item]string{Image: "image", Audio: "audio", Video: "video"}

// Modality returns the input modality a multimodal item checks ("" for
// other items).
func Modality(it Item) string { return mediaItems[it] }

// Result is one item's outcome.
type Result struct {
	Item    Item   `json:"item"`
	Pass    bool   `json:"pass"`
	Skipped bool   `json:"skipped,omitempty"`
	Detail  string `json:"detail,omitempty"`
	MS      int64  `json:"ms,omitempty"`
	// FailedKeys are the native parameters the native item rejected.
	FailedKeys []string `json:"failed_keys,omitempty"`
}

// Report is the probe result for one target.
type Report struct {
	Provider string    `json:"provider"`
	Target   string    `json:"target"`
	Model    string    `json:"model"`
	Release  string    `json:"release,omitempty"`
	At       time.Time `json:"at"`
	Results  []Result  `json:"results"`
	P50MS    int64     `json:"p50_ms,omitempty"`
	P95MS    int64     `json:"p95_ms,omitempty"`
	// Pass is true when no item failed.
	Pass bool `json:"pass"`
}

// Failed returns the failed items.
func (r Report) Failed() []Item {
	var out []Item
	for _, x := range r.Results {
		if !x.Pass && !x.Skipped {
			out = append(out, x.Item)
		}
	}
	return out
}

// Prober runs probes.
type Prober struct {
	Client  *dialect.Client
	Keys    *credential.Pools
	Timeout time.Duration // per call, default 30s
	Samples int           // latency samples, default 3
}

const badKey = "zr-probe-invalid-key-0000000000000000"

func (p *Prober) call(ctx context.Context, t *config.CTarget, key credential.Key, body string, jsonRequired bool) (dialect.Result, string, error) {
	parse := request.Parse
	if t.Spec.Capabilities.Embedding {
		parse = request.ParseEmbeddings
	}
	req, err := parse([]byte(body))
	if err != nil {
		return dialect.Result{}, "", err
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	rec := httptest.NewRecorder()
	res := p.Client.Do(ctx, cctx, dialect.Call{
		Target: t, Key: key, Req: req, JSONRequired: jsonRequired, TTFT: timeout,
		Commit: func(http.Header) {},
	}, rec)
	return res, rec.Body.String(), nil
}

func describe(res dialect.Result) string {
	d := string(res.Class)
	if res.Status != 0 {
		d += " (HTTP " + itoa(res.Status) + ")"
	}
	if res.Detail != "" {
		d += ": " + res.Detail
	}
	return d
}

// Run probes t. The key comes from the provider's pool like real traffic.
func (p *Prober) Run(ctx context.Context, t *config.CTarget, items []Item, release string) Report {
	if len(items) == 0 {
		items = DefaultItems
	}
	rep := Report{Provider: t.Provider.Name, Target: t.Name, Model: t.Spec.Model, Release: release, At: time.Now().UTC(), Pass: true}
	key, kerr := p.Keys.Pick(t.Provider, nil, time.Now())
	add := func(r Result) {
		rep.Results = append(rep.Results, r)
		if !r.Pass && !r.Skipped {
			rep.Pass = false
		}
	}
	if kerr != nil {
		add(Result{Item: Auth, Detail: "no usable credential: " + kerr.Error()})
		return rep
	}
	chat := `{"messages":[{"role":"user","content":"Reply with the single word OK."}],"max_tokens":16}`
	embedding := t.Spec.Capabilities.Embedding
	// generic_json dialects carry no tools and stream only with stream paths.
	generic := t.Provider.Dialect != nil && t.Provider.Dialect.Family == config.FamilyGenericJSON
	if embedding {
		// Embedding models: auth and latency use an embedding request, the
		// chat check becomes the embedding check, chat-only items skip.
		chat = `{"input":["probe one","probe two"]}`
	}
	for _, it := range items {
		start := time.Now()
		r := Result{Item: it}
		if embedding && it == Chat {
			it = Embed
		}
		if embedding && (it == Stream || it == JSON || it == Tools || it == Invalid) {
			r.Skipped, r.Detail = true, "not applicable to embedding models"
			add(r)
			continue
		}
		if (it == Stream && (!t.Provider.Dialect.Streams() || t.Spec.Capabilities.NoStream)) || (it == Tools && generic) {
			r.Skipped, r.Detail = true, "not supported by this target"
			add(r)
			continue
		}
		if m := mediaItems[it]; m != "" && (embedding || generic || !t.Modalities[m]) {
			r.Skipped, r.Detail = true, "target does not declare "+m+" input"
			add(r)
			continue
		}
		if !embedding && it == Embed {
			r.Skipped, r.Detail = true, "not an embedding model"
			add(r)
			continue
		}
		switch it {
		case Auth:
			res, _, _ := p.call(ctx, t, key, chat, false)
			if res.Class != outcome.OK {
				r.Detail = "valid key: " + describe(res)
				break
			}
			if len(t.Provider.Spec.Credentials) == 0 {
				r.Pass, r.Detail = true, "provider has no credentials; wrong-key check skipped"
				break
			}
			bad, _, _ := p.call(ctx, t, credential.Key{Alias: "probe", Value: badKey}, chat, false)
			r.Pass = bad.Class == outcome.UpstreamAuth
			if !r.Pass {
				r.Detail = "wrong key gave " + describe(bad) + ", want upstream_auth (key faults would not rotate keys)"
			}
		case Chat:
			res, _, _ := p.call(ctx, t, key, chat, false)
			r.Pass = res.Class == outcome.OK
			switch {
			case !r.Pass:
				r.Detail = describe(res)
			case res.Usage.Input == 0 && res.Usage.Output == 0:
				r.Detail = "usage not found in the response (token metrics will be empty)"
			}
		case Embed:
			res, _, _ := p.call(ctx, t, key, chat, false)
			r.Item = Embed
			r.Pass = res.Class == outcome.OK
			switch {
			case !r.Pass:
				r.Detail = describe(res)
			case res.Usage.Input == 0:
				r.Detail = "usage not found in the response (token metrics will be empty)"
			}
		case Stream:
			res, body, _ := p.call(ctx, t, key, strings.Replace(chat, `"max_tokens"`, `"stream":true,"max_tokens"`, 1), false)
			r.Pass = res.Class == outcome.OK && strings.Contains(body, "[DONE]")
			if !r.Pass {
				r.Detail = describe(res)
			} else {
				r.Detail = "ttft " + res.TTFT.Round(time.Millisecond).String()
			}
		case JSON:
			res, _, _ := p.call(ctx, t, key, `{"messages":[{"role":"user","content":"Return a JSON object {\"ok\": true}."}],"response_format":{"type":"json_object"},"max_tokens":32}`, true)
			r.Pass = res.Class == outcome.OK
			if !r.Pass {
				r.Detail = describe(res)
			}
		case Tools:
			res, body, _ := p.call(ctx, t, key, `{"messages":[{"role":"user","content":"Call the ping tool."}],"tools":[{"type":"function","function":{"name":"ping","parameters":{"type":"object","properties":{}}}}],"tool_choice":"required","max_tokens":64}`, false)
			r.Pass = res.Class == outcome.OK && hasToolCall(body)
			if !r.Pass {
				r.Detail = describe(res)
				if res.Class == outcome.OK {
					r.Detail = "no tool_calls in the response"
				}
			}
		case Image, Audio, Video:
			res, _, _ := p.call(ctx, t, key, mediaRequests[it], false)
			r.Pass = res.Class == outcome.OK
			switch {
			case res.Class == outcome.Skipped && strings.HasPrefix(res.Detail, "translate:"):
				// The protocol family cannot carry this modality at all.
				r.Detail = "the dialect cannot send " + mediaItems[it] + " input (" + res.Detail + ")"
			case !r.Pass:
				r.Detail = describe(res)
			}
		case Native:
			p.native(ctx, t, key, chat, &r)
		case Invalid:
			res, _, _ := p.call(ctx, t, key, `{"messages":[{"role":"user","content":"hi"}],"temperature":99,"max_tokens":8}`, false)
			r.Pass = res.Class == outcome.RequestInvalid
			if !r.Pass {
				r.Detail = "invalid parameter gave " + describe(res) + ", want request_invalid (caller errors would trigger fallback)"
				if res.Class == outcome.OK {
					r.Detail = "upstream accepted temperature 99; it does not validate parameters"
				}
			}
		case Latency:
			n := p.Samples
			if n <= 0 {
				n = 3
			}
			var ms []int64
			for i := 0; i < n; i++ {
				s := time.Now()
				res, _, _ := p.call(ctx, t, key, chat, false)
				if res.Class != outcome.OK {
					r.Detail = "sample failed: " + describe(res)
					break
				}
				ms = append(ms, time.Since(s).Milliseconds())
			}
			if len(ms) == n {
				sort.Slice(ms, func(i, j int) bool { return ms[i] < ms[j] })
				rep.P50MS, rep.P95MS = ms[(n-1)/2], ms[(n*95+99)/100-1]
				r.Pass, r.Detail = true, "p50 "+itoa(int(rep.P50MS))+"ms p95 "+itoa(int(rep.P95MS))+"ms"
			}
		default:
			r.Skipped, r.Detail = true, "unknown item"
		}
		r.MS = time.Since(start).Milliseconds()
		add(r)
	}
	return rep
}

// nativeSamples are values to probe native parameters with when the
// whitelist does not restrict them.
var nativeSamples = map[string]any{
	"thinking_budget":  1024,
	"media_resolution": "low",
	"reasoning_effort": "low",
	"task_type":        "RETRIEVAL_QUERY",
	"top_k":            40,
	"seed":             7,
}

// native sends base once per whitelisted native parameter, with a sample
// value, and records which the upstream rejects.
func (p *Prober) native(ctx context.Context, t *config.CTarget, key credential.Key, base string, r *Result) {
	keys := make([]string, 0, len(t.Spec.Native))
	for k := range t.Spec.Native {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		r.Skipped, r.Detail = true, "no native parameters declared"
		return
	}
	var notes []string
	tested := 0
	for _, k := range keys {
		var v any
		if vals := t.Spec.Native[k]; len(vals) > 0 {
			v = vals[0]
			if n, err := strconv.Atoi(vals[0]); err == nil {
				v = n
			}
		} else if sv, ok := nativeSamples[k]; ok {
			v = sv
		} else {
			notes = append(notes, k+": no sample value, not checked")
			continue
		}
		var body map[string]any
		_ = json.Unmarshal([]byte(base), &body)
		body["zr_native"] = map[string]any{k: v}
		data, _ := json.Marshal(body)
		res, _, err := p.call(ctx, t, key, string(data), false)
		tested++
		switch {
		case err != nil:
			r.FailedKeys = append(r.FailedKeys, k)
			notes = append(notes, k+": "+err.Error())
		case res.Class != outcome.OK:
			r.FailedKeys = append(r.FailedKeys, k)
			notes = append(notes, k+": "+describe(res))
		}
	}
	if tested == 0 {
		r.Skipped = true
	}
	r.Pass = len(r.FailedKeys) == 0
	r.Detail = strings.Join(notes, "; ")
	if r.Detail == "" {
		r.Detail = strings.Join(keys, ", ") + " accepted"
	}
}

func hasToolCall(body string) bool {
	var c struct {
		Choices []struct {
			Message struct {
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	return json.Unmarshal([]byte(body), &c) == nil && len(c.Choices) > 0 && len(c.Choices[0].Message.ToolCalls) > 0
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// ParseItems parses a comma-separated item list.
func ParseItems(s string) ([]Item, error) {
	if s == "" {
		return nil, nil
	}
	var out []Item
	for _, p := range strings.Split(s, ",") {
		it := Item(strings.TrimSpace(p))
		ok := false
		for _, k := range AllItems {
			if k == it {
				ok = true
			}
		}
		if !ok {
			return nil, &unknownItem{string(it)}
		}
		out = append(out, it)
	}
	return out, nil
}

type unknownItem struct{ name string }

func (e *unknownItem) Error() string { return "unknown probe item " + e.name }
