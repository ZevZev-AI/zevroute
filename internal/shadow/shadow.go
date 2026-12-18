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
	"net/http"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/preprocess"
	"github.com/ZevZev-AI/zevroute/internal/request"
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
	Created time.Time                `json:"created"`
	Expires time.Time                `json:"expires"`
	Timeout time.Duration            `json:"timeout"`

	// primary delivers the primary summary later (inline concurrent mode).
	primary <-chan telemetry.ShadowSummary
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
	res := r.Client.Do(ctx, cctx, dialect.Call{
		Target: t, Key: key, Req: req, Prompt: scene.Prompts[t.Name],
		JSONRequired: scene.Spec.Contract.JSONOutput,
		Headers:      http.Header{"X-Zr-Shadow-Id": {job.ID}},
		Commit:       func(http.Header) {},
	}, w)
	end := r.Now()
	sum = Summarize(res.Class == outcome.OK, string(res.Class), w.Status, w.Bytes(), false, job.JSON)
	sum.Target, sum.MS = job.Target, end.Sub(now).Milliseconds()
	r.count(job, sum.Class)
	if r.Metrics != nil {
		r.Metrics.ShadowDur.WithLabelValues(job.Scene, job.Rule, job.Target).Observe(end.Sub(now).Seconds())
	}

	primary := job.Primary
	if primary == nil && job.primary != nil {
		select {
		case p, ok := <-job.primary:
			if ok {
				primary = &p
			}
		case <-ctx.Done():
		case <-time.After(time.Until(job.Expires)):
		}
	}
	info := &telemetry.ShadowInfo{Rule: job.Rule, ID: job.ID, Generation: job.Generation, Delivery: job.Delivery, Primary: primary, Result: sum}
	if primary != nil {
		info.Agreement = r.compare(job, *primary, sum)
	}
	if r.Traces != nil {
		r.Traces.Add(telemetry.Trace{
			RequestID: job.RequestID, Time: now, Scene: job.Scene, Caller: job.Caller, Release: snap.Release, Mode: "shadow",
			Modalities: req.Features.ModalityList(), Model: req.Features.Model, Result: sum.Class, FallbackLayer: "none", TotalMS: sum.MS,
			Attempts: []telemetry.Attempt{{Stage: "shadow:" + job.Rule, Target: t.Name, Key: key.Alias, Outcome: string(res.Class), Reason: res.Detail, Status: res.Status, MS: sum.MS}},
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

// maxCapture bounds how much of a response is kept for comparison.
const maxCapture = 1 << 20

// Summarize reads an OpenAI chat response (buffered JSON or SSE) for the
// comparison: output length and, when wantJSON, whether the output parses.
func Summarize(ok bool, class string, status int, body []byte, stream, wantJSON bool) telemetry.ShadowSummary {
	s := telemetry.ShadowSummary{OK: ok, Class: class, Status: status}
	if !ok {
		return s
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
	return s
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
