// Package shadow replays a sample of requests against extra targets and
// compares the results with the primary response, without affecting the
// caller (design §7).
//
// A shadow call is a single attempt: no fallback, no retry, never counted in
// the primary metrics and never fed to the target's breaker. Jobs run in
// process (inline, bounded queue) or go through a durable Sink to
// `zevroute shadow-worker`.
package shadow

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/preprocess"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/schema"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// Job is one shadow call. Durable sinks carry it as JSON.
type Job struct {
	ID         string          `json:"id"`
	Scene      string          `json:"scene"`
	Rule       string          `json:"rule"`
	Target     string          `json:"target"`
	Generation int             `json:"generation"`
	Delivery   string          `json:"delivery"`
	Caller     string          `json:"caller,omitempty"`
	RequestID  string          `json:"request_id"`
	Body       json.RawMessage `json:"body"`
	// JSON marks requests that asked for JSON output; the comparison then
	// checks JSON validity on both sides.
	JSON    bool                     `json:"json,omitempty"`
	Primary *telemetry.ShadowSummary `json:"primary,omitempty"`
	// PrimaryText is the primary's output, for rules that compare outputs.
	PrimaryText string        `json:"primary_text,omitempty"`
	Created     time.Time     `json:"created"`
	Expires     time.Time     `json:"expires"`
	Timeout     time.Duration `json:"timeout"`

	// primary delivers the primary result later (inline concurrent mode).
	primary <-chan primaryResult
}

// primaryResult is the primary side handed to a concurrent shadow call.
type primaryResult struct {
	sum  telemetry.ShadowSummary
	text string
}

// ID is the deterministic shadow id: downstream systems can deduplicate on
// it, and it is sent upstream as X-ZR-Shadow-Id.
func ID(generation int, rule, requestID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", generation, rule, requestID)))
	return hex.EncodeToString(sum[:16])
}

// Runner executes shadow jobs against the active snapshot.
type Runner struct {
	Client   *dialect.Client
	Keys     *credential.Pools
	State    state.Store
	Snapshot func() *config.Snapshot
	Switches func() planner.Switches
	Metrics  *telemetry.Metrics
	// Traces receives one trace per shadow call (kept apart from request
	// traces so shadow volume never evicts them).
	Traces *telemetry.Ring
	Log    *slog.Logger
	Now    func() time.Time
}

func (r *Runner) count(job Job, result string) {
	if r.Metrics != nil {
		r.Metrics.ShadowJobs.WithLabelValues(job.Scene, job.Rule, job.Target, result).Inc()
	}
}

// Run executes job and records the comparison. It returns the shadow side's
// summary (Class is a skip reason when nothing was sent).
func (r *Runner) Run(ctx context.Context, job Job) telemetry.ShadowSummary {
	now := r.Now()
	sum := telemetry.ShadowSummary{Target: job.Target, Class: "skipped"}
	skip := func(reason string) telemetry.ShadowSummary {
		r.count(job, reason)
		sum.Class = reason
		return sum
	}
	if !job.Expires.IsZero() && now.After(job.Expires) {
		return skip("expired")
	}
	snap := r.Snapshot()
	if snap == nil {
		return skip("no_configuration")
	}
	scene := snap.Scenes[job.Scene]
	if scene == nil || scene.ShadowGeneration != job.Generation {
		return skip("stale_generation")
	}
	t := snap.Targets[job.Target]
	if t == nil || t.Provider.Status == config.StatusDisabled {
		return skip("target_unavailable")
	}
	if r.Switches != nil {
		if sw := r.Switches(); sw != nil && sw.Disabled(job.Scene, t, now) != "" {
			return skip("switch_disabled")
		}
	}
	req, err := request.Parse(job.Body)
	if err != nil {
		return skip("invalid_request")
	}
	req.Features.Caller, req.Features.Scene, req.Features.RequestID = job.Caller, job.Scene, job.RequestID
	req.Features.Stream = false
	req.Body["stream"] = json.RawMessage("false")
	// Shadow calls skip media preparation (they send the caller's
	// references) but never skip redaction or trimming.
	if req, err = preprocess.ApplyTextSteps(t.Preprocess, req); err != nil {
		return skip("preprocess_failed")
	}

	if max := t.Provider.Spec.Limits.MaxConcurrency; max > 0 {
		rel, ok := r.State.AcquireConcurrency("provider:"+t.Provider.Name, max)
		if !ok {
			return skip("concurrency_full")
		}
		defer rel()
	}
	if q := t.Provider.Spec.Limits.WindowQuota; q != nil {
		qkey := "provider:" + t.Provider.Name
		if q.Scope == "provider_scene" {
			qkey += ":scene:" + job.Scene
		}
		if _, ok, err := r.State.ReserveWindow(qkey, q.Requests, time.Duration(q.WindowMS)*time.Millisecond, now); err != nil || !ok {
			return skip("quota_exhausted")
		}
	}
	key, err := r.Keys.Pick(t.Provider, nil, now)
	if err != nil {
		return skip("no_credential")
	}
	timeout := job.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	w := &Buffer{H: http.Header{}, Limit: maxCapture}
	// The shadow target is held to the scene's output schema like the
	// primary: under enforce a mismatch makes the shadow side fail.
	output, outputSkip := dialect.NewOutputCheck(scene.SchemaMode, scene.SchemaMaxErrors, req, nil)
	res := r.Client.Do(ctx, cctx, dialect.Call{
		Target: t, Key: key, Req: req, Prompt: scene.Prompts[t.Name],
		JSONRequired: scene.Spec.Contract.JSONOutput, Output: output,
		Headers: http.Header{"X-Zr-Shadow-Id": {job.ID}},
		Commit:  func(http.Header) {},
	}, w)
	end := r.Now()
	var shadowText string
	sum, shadowText = summarize(res.Class == outcome.OK, string(res.Class), w.Status, w.Bytes(), false, job.JSON)
	sum.Target, sum.MS = job.Target, end.Sub(now).Milliseconds()
	r.count(job, sum.Class)
	if r.Metrics != nil {
		r.Metrics.ShadowDur.WithLabelValues(job.Scene, job.Rule, job.Target).Observe(end.Sub(now).Seconds())
	}

	primary, primaryText := job.Primary, job.PrimaryText
	if primary == nil && job.primary != nil {
		select {
		case p, ok := <-job.primary:
			if ok {
				primary, primaryText = &p.sum, p.text
			}
		case <-ctx.Done():
		case <-time.After(time.Until(job.Expires)):
		}
	}
	info := &telemetry.ShadowInfo{Rule: job.Rule, ID: job.ID, Generation: job.Generation, Delivery: job.Delivery, Primary: primary, Result: sum}
	if primary != nil {
		info.Agreement = r.compare(job, *primary, sum)
		if info.Agreement == "both_ok" {
			r.compareOutputs(ctx, job, ruleOf(scene, job.Rule), primaryText, shadowText, info)
		}
	}
	if r.Traces != nil {
		r.Traces.Add(telemetry.Trace{
			RequestID: job.RequestID, Time: now, Scene: job.Scene, Caller: job.Caller, Release: snap.Release, Mode: "shadow",
			Modalities: req.Features.ModalityList(), Model: req.Features.Model, Result: sum.Class, FallbackLayer: "none", TotalMS: sum.MS,
			Attempts: []telemetry.Attempt{{Stage: "shadow:" + job.Rule, Target: t.Name, Key: key.Alias, Outcome: string(res.Class), Reason: res.Detail, Status: res.Status, MS: sum.MS, Schema: schemaReport(res, outputSkip)}},
			Shadow:   info,
		})
	}
	if r.Log != nil {
		r.Log.Info("shadow", "shadow", info, "scene", job.Scene, "request_id", job.RequestID)
	}
	return sum
}

func (r *Runner) compare(job Job, p, s telemetry.ShadowSummary) string {
	kind := "both_failed"
	switch {
	case p.OK && s.OK:
		kind = "both_ok"
	case p.OK:
		kind = "primary_only"
	case s.OK:
		kind = "shadow_only"
	}
	if p.Target != "" && p.Target == s.Target {
		// The primary itself was served by the shadow target (possible
		// in concurrent and before_primary modes): nothing to compare.
		r.count(job, "excluded")
		return "excluded"
	}
	if r.Metrics == nil {
		return kind
	}
	labels := []string{job.Scene, job.Rule, job.Target}
	r.Metrics.ShadowAgreement.WithLabelValues(append(labels, kind)...).Inc()
	if kind == "both_ok" && p.OutputChars > 0 {
		r.Metrics.ShadowLenRatio.WithLabelValues(labels...).Observe(float64(s.OutputChars) / float64(p.OutputChars))
	}
	for side, v := range map[string]*bool{"primary": p.JSONValid, "shadow": s.JSONValid} {
		if v != nil {
			r.Metrics.ShadowJSON.WithLabelValues(append(labels, side, fmt.Sprint(*v))...).Inc()
		}
	}
	return kind
}

func ruleOf(scene *config.CScene, name string) *config.CShadow {
	for _, r := range scene.Shadow {
		if r.Name == name {
			return r
		}
	}
	return nil
}

// compareOutputs runs the rule's field and similarity comparisons.
func (r *Runner) compareOutputs(ctx context.Context, job Job, rule *config.CShadow, p, s string, info *telemetry.ShadowInfo) {
	if rule == nil || !rule.Compares() {
		return
	}
	labels := []string{job.Scene, job.Rule, job.Target}
	if len(rule.Fields) > 0 {
		info.Fields = CompareFields(rule.Fields, p, s)
		if r.Metrics != nil {
			for _, f := range rule.Fields {
				r.Metrics.ShadowFields.WithLabelValues(append(labels, f.Name, info.Fields[f.Name])...).Inc()
			}
		}
	}
	if sim := rule.Similarity; sim != nil {
		v, err := r.similarity(ctx, sim, p, s)
		if err != nil {
			r.count(job, "similarity_failed")
			if r.Log != nil {
				r.Log.Warn("shadow similarity failed", "scene", job.Scene, "rule", job.Rule, "error", err)
			}
			return
		}
		info.Similarity = &v
		if r.Metrics != nil {
			r.Metrics.ShadowSimilar.WithLabelValues(labels...).Observe(v)
		}
	}
}

// CompareFields compares each JSON path in the two outputs: match when
// both hold equal values, mismatch when they differ, missing when either
// lacks the path, not_json when either output is not JSON.
func CompareFields(fields []config.CShadowField, p, s string) map[string]string {
	out := make(map[string]string, len(fields))
	pd, perr := parseOutput(p)
	sd, serr := parseOutput(s)
	for _, f := range fields {
		if perr != nil || serr != nil {
			out[f.Name] = "not_json"
			continue
		}
		pv, sv := f.Path.All(pd), f.Path.All(sd)
		switch {
		case len(pv) == 0 || len(sv) == 0:
			out[f.Name] = "missing"
		case reflect.DeepEqual(pv, sv):
			out[f.Name] = "match"
		default:
			out[f.Name] = "mismatch"
		}
	}
	return out
}

// parseOutput reads a model output as JSON, tolerating a ```json fence.
func parseOutput(text string) (any, error) {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "```") && strings.HasSuffix(t, "```") && len(t) >= 6 {
		t = strings.TrimSpace(strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(t, "```"), "```"), "json"))
	}
	var v any
	if err := json.Unmarshal([]byte(t), &v); err != nil {
		return nil, err
	}
	return v, nil
}

// similarity embeds both outputs in one call and returns their cosine.
func (r *Runner) similarity(ctx context.Context, sim *config.CShadowSimilarity, p, s string) (float64, error) {
	clip := func(t string) string {
		if rs := []rune(t); len(rs) > sim.MaxChars {
			return string(rs[:sim.MaxChars])
		}
		return t
	}
	p, s = clip(p), clip(s)
	if strings.TrimSpace(p) == "" || strings.TrimSpace(s) == "" {
		return 0, fmt.Errorf("empty output")
	}
	body, _ := json.Marshal(map[string]any{"input": []string{p, s}})
	req, err := request.ParseEmbeddings(body)
	if err != nil {
		return 0, err
	}
	t := sim.Target
	key, err := r.Keys.Pick(t.Provider, nil, r.Now())
	if err != nil {
		return 0, err
	}
	cctx, cancel := context.WithTimeout(ctx, sim.Timeout)
	defer cancel()
	w := &Buffer{H: http.Header{}, Limit: maxCapture * 4}
	res := r.Client.Do(ctx, cctx, dialect.Call{Target: t, Key: key, Req: req, Commit: func(http.Header) {}}, w)
	if res.Class != outcome.OK {
		return 0, fmt.Errorf("embedding target %s: %s %s", t.Name, res.Class, res.Detail)
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Bytes(), &out); err != nil || len(out.Data) != 2 {
		return 0, fmt.Errorf("embedding target %s: unexpected response", t.Name)
	}
	vecs := [2][]float64{}
	for _, d := range out.Data {
		if d.Index < 0 || d.Index > 1 {
			return 0, fmt.Errorf("embedding target %s: bad index %d", t.Name, d.Index)
		}
		vecs[d.Index] = d.Embedding
	}
	return Cosine(vecs[0], vecs[1])
}

// Cosine is the cosine similarity of two vectors of equal length.
func Cosine(a, b []float64) (float64, error) {
	if len(a) == 0 || len(a) != len(b) {
		return 0, fmt.Errorf("vectors of length %d and %d", len(a), len(b))
	}
	var dot, na, nb float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0, fmt.Errorf("zero vector")
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb)), nil
}

// maxCapture bounds how much of a response is kept for comparison.
const maxCapture = 1 << 20

// Summarize reads an OpenAI chat response (buffered JSON or SSE) for the
// comparison: output length and, when wantJSON, whether the output parses.
func Summarize(ok bool, class string, status int, body []byte, stream, wantJSON bool) telemetry.ShadowSummary {
	s, _ := summarize(ok, class, status, body, stream, wantJSON)
	return s
}

// summarize is Summarize that also returns the output text.
func summarize(ok bool, class string, status int, body []byte, stream, wantJSON bool) (telemetry.ShadowSummary, string) {
	s := telemetry.ShadowSummary{OK: ok, Class: class, Status: status}
	if !ok {
		return s, ""
	}
	var text string
	if stream {
		text = streamText(body)
	} else {
		var c struct {
			Choices []struct {
				Message struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Function struct {
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(body, &c) == nil && len(c.Choices) > 0 {
			m := c.Choices[0].Message
			text = m.Content
			for _, tc := range m.ToolCalls {
				text += tc.Function.Arguments
			}
		}
	}
	s.OutputChars = len([]rune(text))
	if wantJSON {
		v := json.Valid([]byte(strings.TrimSpace(text)))
		s.JSONValid = &v
	}
	return s, text
}

func streamText(body []byte) string {
	var b strings.Builder
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 64<<10), maxCapture)
	for sc.Scan() {
		data, ok := bytes.CutPrefix(sc.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if bytes.Equal(data, []byte("[DONE]")) {
			break
		}
		var ev struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Function struct {
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(data, &ev) != nil || len(ev.Choices) == 0 {
			continue
		}
		b.WriteString(ev.Choices[0].Delta.Content)
		for _, tc := range ev.Choices[0].Delta.ToolCalls {
			b.WriteString(tc.Function.Arguments)
		}
	}
	return b.String()
}

// Buffer is a ResponseWriter that keeps the status and up to Limit bytes.
type Buffer struct {
	H      http.Header
	Status int
	Limit  int
	buf    bytes.Buffer
}

func (b *Buffer) Header() http.Header { return b.H }

func (b *Buffer) WriteHeader(code int) {
	if b.Status == 0 {
		b.Status = code
	}
}

func (b *Buffer) Write(p []byte) (int, error) {
	if b.Status == 0 {
		b.Status = http.StatusOK
	}
	if room := b.Limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

// Flush implements http.Flusher.
func (b *Buffer) Flush() {}

// Bytes returns what was kept.
func (b *Buffer) Bytes() []byte { return b.buf.Bytes() }

func schemaReport(res dialect.Result, skip *schema.Report) *schema.Report {
	if res.Schema == nil && res.Class == outcome.OK {
		return skip
	}
	return res.Schema
}
