package shadow

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// Sink is a durable queue for shadow jobs (design §12 ShadowSink).
type Sink interface {
	Enqueue(ctx context.Context, job Job) error
}

// Inline runs jobs in process from a bounded queue. A full queue drops the
// job: shadow traffic never waits.
type Inline struct {
	q       chan Job
	runner  *Runner
	metrics *telemetry.Metrics
}

// StartInline starts workers that run until ctx ends.
func StartInline(ctx context.Context, r *Runner, size, workers int) *Inline {
	in := &Inline{q: make(chan Job, size), runner: r, metrics: r.Metrics}
	for i := 0; i < workers; i++ {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-in.q:
					in.gauge()
					r.Run(ctx, job)
				}
			}
		}()
	}
	return in
}

func (in *Inline) gauge() {
	if in.metrics != nil {
		in.metrics.ShadowQueue.Set(float64(len(in.q)))
	}
}

// Submit queues job without blocking; false means it was dropped.
func (in *Inline) Submit(job Job) bool {
	select {
	case in.q <- job:
		in.gauge()
		return true
	default:
		return false
	}
}

// Dispatcher decides which requests are sampled and hands jobs to the
// inline queue or the durable sink.
type Dispatcher struct {
	Runner *Runner
	Inline *Inline
	// Sink is required for durable rules; without it they are counted as
	// enqueue_failed.
	Sink Sink
	// MaxMessageBytes bounds a durable job (default 1 MiB).
	MaxMessageBytes int
	// EnqueueTimeout bounds one durable enqueue (default 750ms).
	EnqueueTimeout time.Duration
	// TTL is how long a durable job stays runnable (default 120s).
	TTL time.Duration
}

// Sample returns the rules that pick this request.
func Sample(scene *config.CScene, f request.Features) []*config.CShadow {
	var out []*config.CShadow
	key := f.RequestID
	if scene.Spec.RoutingKey == "header" && f.RouteKey != "" {
		key = f.RouteKey
	}
	for _, r := range scene.Shadow {
		var hit bool
		if r.Hash.Mode == "compat" {
			b := planner.Bucket(r.Hash, "", "", f, key, r.Hash.Modulus)
			hit = b*10000 < r.BasisPoints*r.Hash.Modulus
		} else {
			hit = planner.Bucket(r.Hash, scene.Spec.Salt, "shadow:"+r.Name, f, key, 10000) < r.BasisPoints
		}
		if hit {
			out = append(out, r)
		}
	}
	return out
}

// Pending tracks the shadow jobs of one request across the primary call.
type Pending struct {
	d       *Dispatcher
	scene   *config.CScene
	rules   []*config.CShadow
	f       request.Features
	body    []byte
	json    bool
	started map[string]chan primaryResult // concurrent rules
	queued  map[string]bool               // before_primary rules
	tee     *Tee
}

// Start dispatches what must start before the primary (inline concurrent,
// durable before_primary) and returns the writer to use for the primary
// response, which keeps a copy for the comparison. deadline is the
// primary's absolute deadline.
func (d *Dispatcher) Start(ctx context.Context, scene *config.CScene, rules []*config.CShadow, f request.Features, body []byte, deadline time.Time, w http.ResponseWriter) (*Pending, http.ResponseWriter) {
	p := &Pending{d: d, scene: scene, rules: rules, f: f, body: body,
		json:    f.JSON || scene.Spec.Contract.JSONOutput,
		started: map[string]chan primaryResult{}, queued: map[string]bool{}}
	for _, r := range rules {
		switch {
		case r.Delivery == config.ShadowInline && r.Mode == config.ShadowConcurrent:
			ch := make(chan primaryResult, 1)
			job := p.job(r, nil)
			job.primary = ch
			// The comparison waits at most for the primary's deadline.
			job.Expires = maxTime(job.Expires, deadline.Add(time.Second))
			if d.Inline != nil && d.Inline.Submit(job) {
				p.started[r.Name] = ch
			} else {
				d.Runner.count(job, "dropped")
			}
		case r.Delivery == config.ShadowDurable && r.Enqueue == config.ShadowBeforePrimary:
			// Enqueue only when the primary can afford it.
			if time.Until(deadline) < 1500*time.Millisecond {
				d.Runner.count(p.job(r, nil), "budget_skip")
				continue
			}
			p.queued[r.Name] = d.enqueue(ctx, p.job(r, nil))
		}
	}
	p.tee = &Tee{ResponseWriter: w, Limit: maxCapture}
	return p, p.tee
}

// Finish is called after the primary response with how it went.
func (p *Pending) Finish(ctx context.Context, primary telemetry.ShadowSummary) {
	primary.OutputChars, primary.JSONValid = 0, nil
	var text string
	if primary.OK {
		var s telemetry.ShadowSummary
		s, text = summarize(true, primary.Class, primary.Status, p.tee.Bytes(), p.f.Stream, p.json)
		primary.OutputChars, primary.JSONValid = s.OutputChars, s.JSONValid
	}
	for _, r := range p.rules {
		if ch, ok := p.started[r.Name]; ok {
			pr := primaryResult{sum: primary}
			if r.Compares() {
				pr.text = text
			}
			ch <- pr
			continue
		}
		if p.queued[r.Name] || (r.Delivery == config.ShadowDurable && r.Enqueue == config.ShadowBeforePrimary) {
			continue
		}
		job := p.job(r, &primary)
		if r.Compares() {
			job.PrimaryText = text
		}
		if r.ExcludeIfPrimary && primary.Target == r.Target.Name {
			p.d.Runner.count(job, "excluded")
			continue
		}
		if r.Delivery == config.ShadowDurable {
			// Off the request path: the caller already has its answer.
			go p.d.enqueue(context.WithoutCancel(ctx), job)
			continue
		}
		if p.d.Inline == nil || !p.d.Inline.Submit(job) {
			p.d.Runner.count(job, "dropped")
		}
	}
}

func (p *Pending) job(r *config.CShadow, primary *telemetry.ShadowSummary) Job {
	now := p.d.Runner.Now()
	ttl := p.d.TTL
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	return Job{
		ID: ID(p.scene.ShadowGeneration, r.Name, p.f.RequestID), Scene: p.scene.Name, Rule: r.Name, Target: r.Target.Name,
		Generation: p.scene.ShadowGeneration, Delivery: r.Delivery, Caller: p.f.Caller, RequestID: p.f.RequestID,
		Body: json.RawMessage(p.body), JSON: p.json, Primary: primary, Created: now, Expires: now.Add(ttl), Timeout: r.Timeout,
	}
}

func (d *Dispatcher) enqueue(ctx context.Context, job Job) bool {
	max := d.MaxMessageBytes
	if max <= 0 {
		max = 1 << 20
	}
	if len(job.Body)+len(job.PrimaryText) > max {
		d.Runner.count(job, "size_skip")
		return false
	}
	if d.Sink == nil {
		d.Runner.count(job, "enqueue_failed")
		return false
	}
	timeout := d.EnqueueTimeout
	if timeout <= 0 {
		timeout = 750 * time.Millisecond
	}
	ectx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := d.Sink.Enqueue(ectx, job); err != nil {
		d.Runner.count(job, "enqueue_failed")
		if d.Runner.Log != nil {
			d.Runner.Log.Warn("shadow enqueue failed", "rule", job.Rule, "error", err)
		}
		return false
	}
	d.Runner.count(job, "enqueued")
	return true
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Tee passes a response through and keeps a bounded copy.
type Tee struct {
	http.ResponseWriter
	Limit  int
	Status int
	buf    []byte
}

// WriteHeader implements http.ResponseWriter.
func (t *Tee) WriteHeader(code int) {
	if t.Status == 0 {
		t.Status = code
	}
	t.ResponseWriter.WriteHeader(code)
}

func (t *Tee) Write(p []byte) (int, error) {
	if t.Status == 0 {
		t.Status = http.StatusOK
	}
	if room := t.Limit - len(t.buf); room > 0 {
		if len(p) > room {
			t.buf = append(t.buf, p[:room]...)
		} else {
			t.buf = append(t.buf, p...)
		}
	}
	return t.ResponseWriter.Write(p)
}

// Flush implements http.Flusher (streaming responses).
func (t *Tee) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Bytes returns the copy.
func (t *Tee) Bytes() []byte { return t.buf }
