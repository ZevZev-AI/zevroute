// Package dialect sends one attempt to an upstream and classifies the result.
//
// Callers always speak OpenAI Chat Completions to ZevRoute. Each protocol
// family translates that request for its upstream (OpenAI-compatible,
// Anthropic Messages, Gemini generateContent) and translates the response and
// stream back, so a single fallback chain can mix families freely. The
// declarative dialect engine (design §2.8) layers vendor quirks on top of
// these families in M2.
package dialect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/schema"
	"github.com/ZevZev-AI/zevroute/internal/spool"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// MaxResponseBytes bounds a buffered (non-streaming) upstream response.
const MaxResponseBytes = 16 << 20

// Families lists the protocol families this build implements.
var Families = []string{"openai", "anthropic", "gemini", "generic_json"}

// Call is one upstream attempt.
type Call struct {
	Target       *config.CTarget
	Key          credential.Key
	Req          *request.Request
	JSONRequired bool
	TTFT         time.Duration
	// Commit is invoked exactly once, right before the first byte is written
	// to the client; it sets response headers.
	Commit func(h http.Header)
	// Model is the upstream model name after dialect mapping (set by Do).
	Model string
	// Prompt is the scene's prompt variant for this target, if any.
	Prompt *config.CPrompt
	// Headers are set on the upstream request last (e.g. X-ZR-Shadow-Id).
	Headers http.Header
	// Cache, when set, uses the context cache for this attempt.
	Cache *CacheUse
	// Output, when set, checks a buffered answer against the caller's
	// schema (scene output.schema).
	Output *OutputCheck
	// Integrity are the scene's integrity rules, checked after the
	// dialect's on successful chat responses.
	Integrity []config.CIntegrity
	// Priority is the request's effective priority level, sent upstream as
	// the target's tier value when it has one.
	Priority string
	// ResponseModel, when set, replaces the model name in the answer
	// (scene response.model: logical).
	ResponseModel string
}

// OutputCheck is the scene's output schema check for one request.
type OutputCheck struct {
	Schema    *schema.Schema
	Enforce   bool
	MaxErrors int
}

var sharedSchemas = schema.NewCache(0)

// NewOutputCheck prepares the check of a scene in mode (output.schema) for
// req. It returns nil when nothing is checked; skip, when set, is the report
// to record on successful attempts instead (streams, schemas the gateway
// cannot compile). cache nil uses a process-wide cache.
func NewOutputCheck(mode string, maxErrors int, req *request.Request, cache *schema.Cache) (oc *OutputCheck, skip *schema.Report) {
	if mode != schema.ModeObserve && mode != schema.ModeEnforce || req == nil || req.Embed != nil {
		return nil, nil
	}
	raw := req.OutputSchema()
	if raw == nil {
		return nil, nil
	}
	if req.Features.Stream {
		return nil, &schema.Report{Result: schema.Skipped, Reason: "stream"}
	}
	if cache == nil {
		cache = sharedSchemas
	}
	s, err := cache.Get(raw)
	if err != nil {
		return nil, &schema.Report{Result: schema.Unsupported, Reason: "compile"}
	}
	return &OutputCheck{Schema: s, Enforce: mode == schema.ModeEnforce, MaxErrors: maxErrors}, nil
}

// Usage reports tokens when the upstream returns them. Input counts every
// prompt token, the cached ones included (OpenAI prompt_tokens semantics).
type Usage struct {
	Input  int `json:"input,omitempty"`
	Output int `json:"output,omitempty"`
	// CachedInput is the part of Input read from the upstream's prompt
	// cache; CacheWrite the part written to it (Anthropic).
	CachedInput int `json:"cached_input,omitempty"`
	CacheWrite  int `json:"cache_write,omitempty"`
}

// IsZero reports whether no token count is known.
func (u Usage) IsZero() bool { return u == Usage{} }

func (u Usage) oa() *oaUsage {
	o := &oaUsage{PromptTokens: u.Input, CompletionTokens: u.Output, TotalTokens: u.Input + u.Output}
	if u.CachedInput > 0 {
		o.PromptTokensDetails = &oaPromptDetails{CachedTokens: u.CachedInput}
	}
	return o
}

// Result of one attempt.
type Result struct {
	Class      outcome.Class
	Status     int
	RetryAfter time.Duration
	Detail     string
	Committed  bool
	TTFT       time.Duration
	Usage      Usage
	// KeyCooldown, when set by a dialect error rule, cools the key used.
	KeyCooldown time.Duration
	// UpstreamID is the upstream's request id (dialect request_id_header).
	UpstreamID string
	// Schema is the output schema check, when one ran.
	Schema *schema.Report
	// Elapsed is how long the attempt took (set by the executor).
	Elapsed time.Duration
	// Error is the redacted summary of an upstream error response.
	Error *telemetry.ErrorSummary
	// Integrity names the integrity rule that matched; on a stream (already
	// delivered) it is recorded without changing the class.
	Integrity string
	// Tier is the tier value sent upstream; TrafficType what the upstream
	// reported serving the request with.
	Tier        string
	TrafficType string
}

// family adapts one upstream protocol.
type family interface {
	// build returns the URL path (appended to base_url), body and headers.
	build(call Call, stream bool) (path string, body []byte, h http.Header, err error)
	// auth is where the credential goes unless the dialect says otherwise.
	auth() config.DialectAuth
	// classify maps a non-2xx response.
	classify(status int, h http.Header, body []byte) Result
	// normalize converts a buffered 2xx body into an OpenAI chat.completion.
	// A non-OK class means the body itself signals a failure.
	normalize(data []byte, model string) ([]byte, Result)
	// newStream returns a translator for one streamed response.
	newStream(model string) translator
}

// translator converts upstream SSE events into OpenAI SSE frames.
type translator interface {
	// event handles one upstream event. fail reports a failure signalled in
	// the stream; done reports a complete stream.
	event(ev sseEvent) (frames [][]byte, fail *Result, done bool)
	// finish is called at EOF; ok is false when EOF is not a valid end.
	finish() (frames [][]byte, ok bool)
	// started reports whether content (text or a tool call) has begun.
	started() bool
	// filtered reports whether the upstream ended the stream for safety.
	filtered() bool
}

// Client is the upstream HTTP client.
type Client struct {
	HTTP *http.Client
	// Plugins runs dialect plugins (nil: dialects with a plugin are sent
	// without it, which the gateway never configures).
	Plugins PluginHost
	// Spool expands spooled media markers in request bodies, streaming
	// each blob from disk (nil: bodies are sent as rendered).
	Spool *spool.Spool

	tokens tokenCache
}

// NewClient builds a client that never follows redirects or uses proxies.
func NewClient() *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.MaxIdleConnsPerHost = 256
	return &Client{HTTP: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

var contentFilterHints = []string{"content_filter", "content policy", "content_policy", "safety", "blocked", "prohibited", "moderation"}
var contextLengthHints = []string{"context_length", "context length", "maximum context", "too many tokens", "max_tokens is too large", "prompt is too long"}

func hasAny(s string, hints []string) bool {
	s = strings.ToLower(s)
	for _, h := range hints {
		if strings.Contains(s, h) {
			return true
		}
	}
	return false
}

// Do performs the attempt. parent is the caller's context; ctx carries the
// attempt deadline.
func (c *Client) Do(parent, ctx context.Context, call Call, w http.ResponseWriter) (res Result) {
	start := time.Now()
	stream := call.Req.Features.Stream
	var tier, traffic string
	defer func() {
		// Every attempt records the tier it asked for, failures included.
		res.Tier, res.TrafficType = tier, traffic
	}()
	rd, err := Render(call)
	if err != nil {
		// A request this dialect cannot express is skipped, not terminal:
		// another candidate in the chain may still serve it.
		return Result{Class: outcome.Skipped, Detail: "translate: " + err.Error()}
	}
	fam, d := rd.fam, rd.dialect
	call.Model = rd.Model
	tier = rd.Tier
	commit := call.Commit
	call.Commit = func(h http.Header) {
		if commit != nil {
			commit(h)
		}
		h.Set("X-ZR-Upstream-Model", rd.Model)
		if traffic != "" {
			h.Set("X-ZR-Upstream-Traffic-Type", traffic)
		}
	}
	if isEmbed(call) {
		stream = false
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var ttftTimer *time.Timer
	if call.TTFT > 0 {
		ttftTimer = time.AfterFunc(call.TTFT, func() { cancel(errors.New("ttft")) })
		defer ttftTimer.Stop()
	}
	firstByte := func() time.Duration {
		if ttftTimer != nil {
			ttftTimer.Stop()
		}
		return time.Since(start)
	}

	if err := c.authorizeToken(ctx, rd.Header, rd.token); err != nil {
		if parent.Err() != nil {
			return Result{Class: outcome.Cancelled, Detail: "token"}
		}
		var te *TokenError
		if errors.As(err, &te) {
			return Result{Class: te.Class, Detail: te.Error()}
		}
		return Result{Class: classifyTransport(parent, err), Detail: "token"}
	}
	if spool.Has(rd.Body) && (c.plugin(d, "transform_request") != nil || c.plugin(d, "sign") != nil) {
		// Request plugins see (and sign) the whole body.
		if rd.Body, err = c.Spool.Materialize(rd.Body); err != nil {
			return Result{Class: outcome.Skipped, Detail: "media spool: " + err.Error()}
		}
	}
	if err := c.pluginRequestHooks(ctx, &rd, call, stream); err != nil {
		if parent.Err() != nil {
			return Result{Class: outcome.Cancelled, Detail: "plugin"}
		}
		// Nothing was sent: another candidate may still serve it.
		return Result{Class: outcome.Skipped, Detail: "plugin: " + err.Error()}
	}
	// Spooled media streams from disk as the body is written; an upload cut
	// off midway is a transport error after submission began (broken).
	body, size, err := c.Spool.Expand(rd.Body)
	if err != nil {
		return Result{Class: outcome.Skipped, Detail: "media spool: " + err.Error()}
	}
	defer body.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rd.URL, body)
	if err != nil {
		return Result{Class: outcome.UpstreamAuth, Detail: "bad_url"}
	}
	req.ContentLength = size
	req.GetBody = nil
	req.Header = rd.Header
	if err := c.signRequest(req, rd.token, rd.Body); err != nil {
		var te *TokenError
		if errors.As(err, &te) {
			return Result{Class: te.Class, Detail: "sigv4: " + te.Detail}
		}
		return Result{Class: outcome.Skipped, Detail: "sigv4: " + err.Error()}
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Result{Class: classifyTransport(parent, err), Detail: "transport"}
	}
	defer resp.Body.Close()
	upstreamID := ""
	if d != nil && d.RequestID != "" {
		upstreamID = resp.Header.Get(d.RequestID)
	}
	if d != nil && d.Priority != nil && d.Priority.TrafficHeader != "" {
		traffic = safeTraffic(resp.Header.Get(d.Priority.TrafficHeader))
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ttft := firstByte()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		r, ok := c.pluginClassify(ctx, d, resp.StatusCode, resp.Header, snippet)
		if !ok {
			r, ok = applyRules(d, resp.StatusCode, resp.Header, snippet, stream, false)
		}
		if !ok {
			r = fam.classify(resp.StatusCode, resp.Header, snippet)
		}
		if cacheMiss(call, resp.StatusCode, snippet) {
			r = Result{Class: outcome.RequestInvalid, Status: resp.StatusCode, Detail: DetailCacheMiss}
		}
		r.TTFT, r.UpstreamID = ttft, upstreamID
		r.Error = summarizeError(snippet, call.Key.Value)
		return r
	}
	if stream {
		// For streams the TTFT clock runs until content begins.
		tr := fam.newStream(call.Model)
		if p := c.plugin(d, "transform_response"); p != nil {
			tr = &pluginStream{translator: tr, c: c, ctx: ctx, p: p, headers: flat(resp.Header)}
		}
		if call.ResponseModel != "" {
			tr = &modelStream{translator: tr, model: call.ResponseModel}
		}
		r := c.stream(parent, resp, tr, call, w, firstByte)
		if ur, ok := tr.(usageReporter); ok && r.Committed {
			// Families that track the upstream's counts themselves (cache
			// writes included) win over what the frames carried.
			if u := ur.usage(); !u.IsZero() {
				r.Usage = u
			}
		}
		if r.Class == outcome.OK && r.Committed {
			// Already delivered: a match is recorded, not retried.
			if rule := checkIntegrity(call, resp.StatusCode, resp.Header, r.Usage); rule != nil {
				r.Integrity = rule.Name
			}
		}
		r.UpstreamID = upstreamID
		return r
	}
	ttft := firstByte()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return Result{Class: classifyTransport(parent, err), Detail: "read_body", TTFT: ttft, UpstreamID: upstreamID}
	}
	if len(data) > MaxResponseBytes {
		return Result{Class: outcome.InvalidOutput, Detail: "too_large", TTFT: ttft, UpstreamID: upstreamID}
	}
	if data, err = c.pluginTransform(ctx, d, resp.StatusCode, resp.Header, data); err != nil {
		return Result{Class: outcome.InvalidOutput, Status: resp.StatusCode, Detail: "plugin: " + err.Error(), TTFT: ttft, UpstreamID: upstreamID}
	}
	if r, ok := c.pluginClassify(ctx, d, resp.StatusCode, resp.Header, data); ok {
		r.TTFT, r.UpstreamID = ttft, upstreamID
		return r
	}
	if r, ok := applyRules(d, resp.StatusCode, resp.Header, data, false, true); ok {
		r.TTFT, r.UpstreamID = ttft, upstreamID
		return r
	}
	if traffic == "" && d != nil && d.Priority != nil && d.Priority.TrafficField != nil {
		traffic = trafficAt(data, d.Priority.TrafficField)
	}
	var normalized []byte
	var r Result
	if isEmbed(call) {
		normalized, r = fam.(embedder).normalizeEmbed(data, call.Model, call.Req.Embed)
	} else {
		var nr Result
		normalized, nr = fam.normalize(data, call.Model)
		if nr.Class != "" && nr.Class != outcome.OK {
			nr.TTFT, nr.UpstreamID = ttft, upstreamID
			return nr
		}
		r = validate(normalized, call.JSONRequired)
		if !nr.Usage.IsZero() {
			// The family read the upstream's own counts (cache writes
			// included), which the normalized body cannot carry.
			r.Usage = nr.Usage
		}
		if d != nil && (d.UsageIn != nil || d.UsageOut != nil || d.UsageCached != nil) {
			r.Usage = usageFrom(d, data, r.Usage)
		}
		if r.Class == outcome.OK {
			if rule := checkIntegrity(call, resp.StatusCode, resp.Header, r.Usage); rule != nil {
				r = Result{Class: rule.Class, Status: resp.StatusCode, Detail: rule.Detail, Integrity: rule.Name, Usage: r.Usage}
			}
		}
		if r.Class == outcome.OK && call.Output != nil {
			r.Schema = checkOutput(normalized, call.Output)
			if call.Output.Enforce && (r.Schema.Result == schema.Mismatch || r.Schema.Result == schema.NotJSON) {
				r.Class, r.Detail = outcome.SchemaMismatch, "schema_"+r.Schema.Result
			}
		}
	}
	r.TTFT, r.UpstreamID = ttft, upstreamID
	if r.Class != outcome.OK {
		return r
	}
	if isEmbed(call) && d != nil && (d.UsageIn != nil || d.UsageOut != nil || d.UsageCached != nil) {
		r.Usage = usageFrom(d, data, r.Usage)
	}
	if call.ResponseModel != "" {
		normalized = withModel(normalized, call.ResponseModel)
	}
	call.Commit(w.Header())
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	r.Committed = true
	if _, err := w.Write(normalized); err != nil {
		r.Class, r.Detail = outcome.StreamBroken, "client_write"
	}
	return r
}

func classifyTransport(parent context.Context, err error) outcome.Class {
	if parent.Err() != nil {
		return outcome.Cancelled
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return outcome.ConnectFailed
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return outcome.ConnectFailed
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return outcome.Timeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return outcome.Timeout
	}
	return outcome.Broken
}

// classifyStatus is the shared HTTP status mapping; families refine it.
func classifyStatus(status int, h http.Header, body string) Result {
	r := Result{Status: status, Detail: "http_" + strconv.Itoa(status)}
	retryAfter := parseRetryAfter(h.Get("Retry-After"))
	switch {
	case status == http.StatusTooManyRequests:
		r.Class, r.RetryAfter = outcome.Overloaded, retryAfter
	case status == http.StatusServiceUnavailable && retryAfter > 0:
		r.Class, r.RetryAfter = outcome.Overloaded, retryAfter
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		r.Class = outcome.Timeout
	case status >= 500:
		r.Class = outcome.Unavailable
	case status == 401 || status == 402 || status == 403 || status == 404:
		r.Class = outcome.UpstreamAuth
	case hasAny(body, contentFilterHints):
		r.Class = outcome.ContentFiltered
	case hasAny(body, contextLengthHints):
		r.Class, r.Detail = outcome.RequestInvalid, "context_length"
	default:
		r.Class = outcome.RequestInvalid
	}
	return r
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

type completion struct {
	Choices []struct {
		Message struct {
			Content   json.RawMessage   `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error json.RawMessage `json:"error"`
	Usage *oaUsage        `json:"usage"`
}

// validate checks a normalized OpenAI chat.completion.
func validate(data []byte, jsonRequired bool) Result {
	var c completion
	if err := json.Unmarshal(data, &c); err != nil {
		return Result{Class: outcome.InvalidOutput, Detail: "malformed_json"}
	}
	if len(c.Choices) == 0 {
		if len(c.Error) > 0 && string(c.Error) != "null" {
			// "HTTP 200 wrapping an error": classify from the embedded error.
			if hasAny(string(c.Error), contentFilterHints) {
				return Result{Class: outcome.ContentFiltered, Detail: "embedded_error"}
			}
			return Result{Class: outcome.Unavailable, Detail: "embedded_error"}
		}
		return Result{Class: outcome.InvalidOutput, Detail: "no_choices"}
	}
	usage := c.Usage.usage()
	first := c.Choices[0]
	var text string
	_ = json.Unmarshal(first.Message.Content, &text)
	if first.FinishReason == "content_filter" && strings.TrimSpace(text) == "" {
		return Result{Class: outcome.ContentFiltered, Detail: "finish_content_filter", Usage: usage}
	}
	if jsonRequired && len(first.Message.ToolCalls) == 0 && !json.Valid([]byte(stripFence(text))) {
		return Result{Class: outcome.InvalidOutput, Detail: "json_contract", Usage: usage}
	}
	return Result{Class: outcome.OK, Usage: usage}
}

// stripFence tolerates a single surrounding ```json fence.
func stripFence(s string) string { return schema.StripFence(s) }

// checkOutput checks the first choice of a normalized chat.completion.
// Answers given as tool calls are not checked.
func checkOutput(normalized []byte, oc *OutputCheck) *schema.Report {
	var c completion
	if json.Unmarshal(normalized, &c) != nil || len(c.Choices) == 0 {
		return &schema.Report{Result: schema.NotJSON}
	}
	first := c.Choices[0]
	if len(first.Message.ToolCalls) > 0 {
		return &schema.Report{Result: schema.Skipped, Reason: "tool_calls"}
	}
	var text string
	_ = json.Unmarshal(first.Message.Content, &text)
	rep := oc.Schema.Check(text, oc.MaxErrors)
	return &rep
}

func (c *Client) stream(parent context.Context, resp *http.Response, tr translator, call Call, w http.ResponseWriter, firstByte func() time.Duration) Result {
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	format := config.StreamSSE
	if d := call.Target.Provider.Dialect; d != nil {
		format = d.StreamFormat
	}
	var reader eventReader
	br := bufio.NewReaderSize(resp.Body, 32<<10)
	switch format {
	case config.StreamAWSEventStream:
		if media != "application/vnd.amazon.eventstream" {
			return Result{Class: outcome.InvalidOutput, Detail: "not_event_stream"}
		}
		reader = &awsEventReader{r: br}
	case config.StreamNDJSON:
		if !ndjsonMedia[media] {
			return Result{Class: outcome.InvalidOutput, Detail: "not_event_stream"}
		}
		reader = &ndjsonReader{r: br}
	default:
		if media != "text/event-stream" {
			return Result{Class: outcome.InvalidOutput, Detail: "not_event_stream"}
		}
		reader = newSSEReader(br)
	}
	var pending [][]byte
	pendingBytes := 0
	var ttft time.Duration
	done := false

	// Read until content begins so a dead or erroring stream can still fall
	// back before anything reaches the client.
	for !tr.started() && !done {
		ev, err := reader.next()
		if err == io.EOF {
			frames, ok := tr.finish()
			pending = append(pending, frames...)
			if !ok || !tr.started() {
				return emptyStream(tr)
			}
			done = true
			break
		}
		if err != nil {
			return Result{Class: classifyTransport(parent, err), Detail: "before_first_event"}
		}
		frames, fail, d := tr.event(ev)
		if fail != nil {
			return *fail
		}
		for _, f := range frames {
			pending = append(pending, f)
			pendingBytes += len(f)
		}
		if pendingBytes > 1<<20 {
			return Result{Class: outcome.InvalidOutput, Detail: "oversized_preamble"}
		}
		if d {
			done = true
			if !tr.started() {
				return emptyStream(tr)
			}
		}
	}
	ttft = firstByte()

	call.Commit(w.Header())
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	res := Result{Class: outcome.OK, Committed: true, TTFT: ttft}
	write := func(frames [][]byte) bool {
		for _, f := range frames {
			if u, ok := frameUsage(f); ok {
				res.Usage = u
			}
			if _, err := w.Write(f); err != nil {
				res.Class, res.Detail = outcome.StreamBroken, "client_write"
				return false
			}
		}
		_ = rc.Flush()
		return true
	}
	if !write(pending) || done {
		return res
	}
	broken := func(detail string) Result {
		res.Class, res.Detail = outcome.StreamBroken, detail
		if parent.Err() != nil {
			res.Class = outcome.Cancelled
			return res
		}
		_, _ = io.WriteString(w, "data: {\"error\":{\"code\":\"stream_broken\",\"message\":\"upstream stream interrupted\"}}\n\n")
		_ = rc.Flush()
		return res
	}
	for {
		ev, err := reader.next()
		if err == io.EOF {
			frames, ok := tr.finish()
			if !write(frames) {
				return res
			}
			if !ok {
				return broken("unexpected_eof")
			}
			return res
		}
		if err != nil {
			return broken("upstream_read")
		}
		frames, fail, d := tr.event(ev)
		if !write(frames) {
			return res
		}
		if fail != nil {
			return broken("stream_error_event")
		}
		if d {
			return res
		}
	}
}

// checkIntegrity returns the first integrity rule (the dialect's, then the
// scene's) that matches a successful chat response. Rules that fail to
// evaluate do not match.
func checkIntegrity(call Call, status int, h http.Header, u Usage) *config.CIntegrity {
	var d *config.CDialect
	if call.Target != nil && call.Target.Provider != nil {
		d = call.Target.Provider.Dialect
	}
	if (d == nil || len(d.Integrity) == 0) && len(call.Integrity) == 0 || call.Req == nil || isEmbed(call) {
		return nil
	}
	f := call.Req.Features
	vars := mapping.IntegrityVars{
		Usage: map[string]int64{"input": int64(u.Input), "output": int64(u.Output), "cached_input": int64(u.CachedInput), "cache_write": int64(u.CacheWrite)},
		Features: map[string]any{
			"images": int64(f.Media["image"]), "audios": int64(f.Media["audio"]), "videos": int64(f.Media["video"]), "files": int64(f.Media["file"]),
			"messages": int64(f.Messages), "stream": f.Stream, "json": f.JSON, "tools": f.Tools,
		},
		Target:   map[string]string{"name": call.Target.Name, "provider": call.Target.Provider.Name, "model": call.Target.Model},
		Response: map[string]any{"status": int64(status), "headers": mapping.LowerHeader(h)},
	}
	var rules []config.CIntegrity
	if d != nil {
		rules = d.Integrity
	}
	for _, list := range [][]config.CIntegrity{rules, call.Integrity} {
		for i := range list {
			if ok, err := list[i].When.EvalIntegrity(vars); err == nil && ok {
				return &list[i]
			}
		}
	}
	return nil
}

// usageReporter is a translator that reads the upstream's token counts.
type usageReporter interface{ usage() Usage }

// frameUsage reads the usage object of an OpenAI chunk frame, if any.
func frameUsage(f []byte) (Usage, bool) {
	if !bytes.Contains(f, []byte(`"usage"`)) {
		return Usage{}, false
	}
	payload, ok := bytes.CutPrefix(bytes.TrimSpace(f), []byte("data: "))
	if !ok {
		return Usage{}, false
	}
	var c struct {
		Usage *oaUsage `json:"usage"`
	}
	if json.Unmarshal(payload, &c) != nil || c.Usage == nil {
		return Usage{}, false
	}
	return c.Usage.usage(), true
}

func emptyStream(tr translator) Result {
	if tr.filtered() {
		return Result{Class: outcome.ContentFiltered, Detail: "stream_filtered"}
	}
	return Result{Class: outcome.InvalidOutput, Detail: "empty_stream"}
}

// sseEvent is one server-sent event.
type sseEvent struct {
	name string
	data []byte
}

type sseReader struct{ r *bufio.Reader }

func newSSEReader(r *bufio.Reader) *sseReader { return &sseReader{r: r} }

// next returns the next event with a data field; comments are skipped.
func (s *sseReader) next() (sseEvent, error) {
	var ev sseEvent
	var data [][]byte
	for {
		line, err := s.r.ReadBytes('\n')
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			if len(data) > 0 {
				ev.data = bytes.Join(data, []byte("\n"))
				return ev, nil
			}
			if err != nil {
				return ev, err
			}
			ev = sseEvent{}
			continue
		}
		switch {
		case trimmed[0] == ':':
		case bytes.HasPrefix(trimmed, []byte("event:")):
			ev.name = string(bytes.TrimSpace(trimmed[len("event:"):]))
		case bytes.HasPrefix(trimmed, []byte("data:")):
			data = append(data, bytes.TrimPrefix(trimmed[len("data:"):], []byte(" ")))
		}
		if err != nil {
			if len(data) > 0 {
				ev.data = bytes.Join(data, []byte("\n"))
				return ev, nil
			}
			return ev, err
		}
	}
}

func frame(v any) []byte {
	b, _ := json.Marshal(v)
	return append(append([]byte("data: "), b...), '\n', '\n')
}

var doneFrame = []byte("data: [DONE]\n\n")
