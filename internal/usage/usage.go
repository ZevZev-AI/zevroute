// Package usage delivers per-attempt usage events (token counts and
// outcomes, never content) to pluggable sinks for metering and
// reconciliation.
package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// Event is one upstream attempt. It carries no request or response
// content.
type Event struct {
	Time       time.Time        `json:"time"`
	RequestID  string           `json:"request_id"`
	Scene      string           `json:"scene"`
	Caller     string           `json:"caller,omitempty"`
	Stage      string           `json:"stage"`
	Target     string           `json:"target"`
	Provider   string           `json:"provider"`
	Model      string           `json:"model"`
	Key        string           `json:"key,omitempty"`
	UpstreamID string           `json:"upstream_id,omitempty"`
	Outcome    string           `json:"outcome"`
	Reason     string           `json:"reason,omitempty"`
	Status     int              `json:"status,omitempty"`
	Stream     bool             `json:"stream,omitempty"`
	Hedge      bool             `json:"hedge,omitempty"`
	Delivered  bool             `json:"delivered,omitempty"`
	MS         int64            `json:"ms"`
	Tokens     telemetry.Tokens `json:"tokens"`
	Integrity  string           `json:"integrity,omitempty"`
}

// Sink receives batches of events.
type Sink interface {
	Name() string
	Send(ctx context.Context, batch []Event) error
}

// Options tune a Dispatcher.
type Options struct {
	// Queue is the per-sink buffer (default 10000); a full queue drops.
	Queue int
	// Batch is the most events per Send (default 100).
	Batch int
	// Flush is the longest an event waits for a batch (default 1s).
	Flush time.Duration
	// Timeout bounds one Send (default 5s).
	Timeout time.Duration
	// Metrics counts deliveries (nil: none).
	Metrics *telemetry.Metrics
}

// Dispatcher fans events out to sinks, each with its own queue and worker
// so a slow sink never delays requests or other sinks.
type Dispatcher struct {
	o      Options
	lanes  []*lane
	wg     sync.WaitGroup
	mu     sync.RWMutex
	closed bool
}

type lane struct {
	sink Sink
	ch   chan Event
}

// New starts a dispatcher; Close flushes it.
func New(o Options, sinks ...Sink) *Dispatcher {
	if o.Queue <= 0 {
		o.Queue = 10000
	}
	if o.Batch <= 0 {
		o.Batch = 100
	}
	if o.Flush <= 0 {
		o.Flush = time.Second
	}
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Second
	}
	d := &Dispatcher{o: o}
	for _, s := range sinks {
		l := &lane{sink: s, ch: make(chan Event, o.Queue)}
		d.lanes = append(d.lanes, l)
		d.wg.Add(1)
		go d.run(l)
	}
	return d
}

// Emit queues e for every sink without blocking.
func (d *Dispatcher) Emit(e Event) {
	if d == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, l := range d.lanes {
		if d.closed {
			d.count(l.sink.Name(), "dropped", 1)
			continue
		}
		select {
		case l.ch <- e:
		default:
			d.count(l.sink.Name(), "dropped", 1)
		}
	}
}

// Close stops accepting events and waits (bounded by ctx) for queued ones.
func (d *Dispatcher) Close(ctx context.Context) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		for _, l := range d.lanes {
			close(l.ch)
		}
	}
	d.mu.Unlock()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (d *Dispatcher) run(l *lane) {
	defer d.wg.Done()
	t := time.NewTicker(d.o.Flush)
	defer t.Stop()
	var batch []Event
	send := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), d.o.Timeout)
		err := l.sink.Send(ctx, batch)
		cancel()
		res := "ok"
		if err != nil {
			res = "failed"
		}
		d.count(l.sink.Name(), res, len(batch))
		batch = nil
	}
	for {
		select {
		case e, ok := <-l.ch:
			if !ok {
				send()
				return
			}
			batch = append(batch, e)
			if len(batch) >= d.o.Batch {
				send()
			}
		case <-t.C:
			send()
		}
	}
}

func (d *Dispatcher) count(sink, result string, n int) {
	if m := d.o.Metrics; m != nil && m.UsageEvents != nil {
		m.UsageEvents.WithLabelValues(sink, result).Add(float64(n))
	}
}

// LogSink writes each event as one structured log line ("usage").
type LogSink struct{ Log *slog.Logger }

func (LogSink) Name() string { return "log" }

func (s LogSink) Send(ctx context.Context, batch []Event) error {
	for _, e := range batch {
		s.Log.LogAttrs(ctx, slog.LevelInfo, "usage", slog.Any("event", e))
	}
	return nil
}

// WebhookSink POSTs {"events": [...]} to URL. Non-2xx answers fail the
// batch, which is counted and not retried.
type WebhookSink struct {
	URL     string
	Headers map[string]string
	Client  *http.Client
}

func (WebhookSink) Name() string { return "webhook" }

func (s WebhookSink) Send(ctx context.Context, batch []Event) error {
	body, err := json.Marshal(map[string]any{"events": batch})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range s.Headers {
		req.Header.Set(k, v)
	}
	c := s.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("usage webhook: HTTP %d", resp.StatusCode)
	}
	return nil
}
