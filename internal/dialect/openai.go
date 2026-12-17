// Package dialect sends one attempt to an upstream and classifies the result.
// M1 implements the OpenAI-compatible chat family; the declarative dialect
// engine (§2.8) builds on the same Call/Result contract in M2.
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
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// MaxResponseBytes bounds a buffered (non-streaming) upstream response.
const MaxResponseBytes = 16 << 20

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
}

// Usage reports tokens when the upstream returns them.
type Usage struct {
	Input  int `json:"input,omitempty"`
	Output int `json:"output,omitempty"`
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
}

// Client is the upstream HTTP client.
type Client struct {
	HTTP *http.Client
}

// NewClient builds a client that never follows redirects or uses proxies.
func NewClient() *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.MaxIdleConnsPerHost = 256
	tr.ResponseHeaderTimeout = 0
	return &Client{HTTP: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

var contentFilterHints = []string{"content_filter", "content policy", "content_policy", "safety", "blocked", "prohibited", "moderation"}
var contextLengthHints = []string{"context_length", "context length", "maximum context", "too many tokens", "max_tokens is too large"}

func hasAny(s string, hints []string) bool {
	s = strings.ToLower(s)
	for _, h := range hints {
		if strings.Contains(s, h) {
			return true
		}
	}
	return false
}

func (c *Client) body(call Call) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(call.Req.Body)+len(call.Req.Native))
	for k, v := range call.Req.Body {
		out[k] = v
	}
	model, _ := json.Marshal(call.Target.Model)
	out["model"] = model
	for k, v := range call.Req.Native {
		if call.Target.AllowsNative(k, call.Req.Features.Native[k]) {
			out[k] = v
		}
	}
	return json.Marshal(out)
}

// Do performs the attempt. parent is the caller's context; ctx carries the
// attempt deadline.
func (c *Client) Do(parent, ctx context.Context, call Call, w http.ResponseWriter) Result {
	start := time.Now()
	body, err := c.body(call)
	if err != nil {
		return Result{Class: outcome.RequestInvalid, Detail: "encode"}
	}
	prov := call.Target.Provider
	url := strings.TrimRight(prov.Spec.BaseURL, "/") + "/chat/completions"

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var ttftTimer *time.Timer
	errTTFT := errors.New("ttft")
	if call.TTFT > 0 {
		ttftTimer = time.AfterFunc(call.TTFT, func() { cancel(errTTFT) })
		defer ttftTimer.Stop()
	}
	firstByte := func() time.Duration {
		if ttftTimer != nil {
			ttftTimer.Stop()
		}
		return time.Since(start)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Result{Class: outcome.UpstreamAuth, Detail: "bad_url"}
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	for k, v := range prov.Spec.Headers {
		req.Header.Set(k, v)
	}
	for k, v := range call.Target.Spec.Headers {
		req.Header.Set(k, v)
	}
	if call.Key.Value != "" {
		req.Header.Set("Authorization", "Bearer "+call.Key.Value)
	}
	if call.Req.Features.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Result{Class: classifyTransport(parent, err), Detail: "transport"}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ttft := firstByte()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		r := classifyStatus(resp.StatusCode, resp.Header, string(snippet))
		r.TTFT = ttft
		return r
	}

	if call.Req.Features.Stream {
		// For streams the TTFT clock runs until the first data event.
		return c.stream(parent, resp, call, w, firstByte)
	}
	ttft := firstByte()

	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return Result{Class: classifyTransport(parent, err), Detail: "read_body", TTFT: ttft}
	}
	if len(data) > MaxResponseBytes {
		return Result{Class: outcome.InvalidOutput, Detail: "too_large", TTFT: ttft}
	}
	r := validate(data, call.JSONRequired)
	r.TTFT = ttft
	if r.Class != outcome.OK {
		return r
	}
	call.Commit(w.Header())
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	r.Committed = true
	if _, err := w.Write(data); err != nil {
		r.Class = outcome.StreamBroken
		r.Detail = "client_write"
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
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error json.RawMessage `json:"error"`
	Usage *struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
	} `json:"usage"`
}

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
	var usage Usage
	if c.Usage != nil {
		usage = Usage{Input: c.Usage.Prompt, Output: c.Usage.Completion}
	}
	first := c.Choices[0]
	var text string
	_ = json.Unmarshal(first.Message.Content, &text)
	if first.FinishReason == "content_filter" && strings.TrimSpace(text) == "" {
		return Result{Class: outcome.ContentFiltered, Detail: "finish_content_filter", Usage: usage}
	}
	if jsonRequired && !json.Valid([]byte(strings.TrimSpace(text))) {
		return Result{Class: outcome.InvalidOutput, Detail: "json_contract", Usage: usage}
	}
	return Result{Class: outcome.OK, Usage: usage}
}

func (c *Client) stream(parent context.Context, resp *http.Response, call Call, w http.ResponseWriter, firstByte func() time.Duration) Result {
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if media != "text/event-stream" {
		return Result{Class: outcome.InvalidOutput, Detail: "not_event_stream"}
	}
	reader := bufio.NewReaderSize(resp.Body, 32<<10)
	var pending bytes.Buffer
	var ttft time.Duration
	// Read until the first data event so a dead or erroring stream can still
	// fall back before anything reaches the client.
	for {
		line, err := reader.ReadBytes('\n')
		pending.Write(line)
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			payload := bytes.TrimSpace(trimmed[len("data:"):])
			if bytes.Equal(payload, []byte("[DONE]")) {
				return Result{Class: outcome.InvalidOutput, Detail: "empty_stream"}
			}
			var probe struct {
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(payload, &probe) == nil && len(probe.Error) > 0 && string(probe.Error) != "null" {
				if hasAny(string(probe.Error), contentFilterHints) {
					return Result{Class: outcome.ContentFiltered, Detail: "stream_error_event"}
				}
				return Result{Class: outcome.Unavailable, Detail: "stream_error_event"}
			}
			ttft = firstByte()
			break
		}
		if err != nil {
			return Result{Class: classifyTransport(parent, err), Detail: "before_first_event"}
		}
		if pending.Len() > 1<<20 {
			return Result{Class: outcome.InvalidOutput, Detail: "oversized_preamble"}
		}
	}

	call.Commit(w.Header())
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	res := Result{Class: outcome.OK, Committed: true, TTFT: ttft}
	if _, err := w.Write(pending.Bytes()); err != nil {
		res.Class, res.Detail = outcome.StreamBroken, "client_write"
		return res
	}
	_ = rc.Flush()
	buf := make([]byte, 16<<10)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				res.Class, res.Detail = outcome.StreamBroken, "client_write"
				return res
			}
			_ = rc.Flush()
		}
		if err == io.EOF {
			return res
		}
		if err != nil {
			res.Class, res.Detail = outcome.StreamBroken, "upstream_read"
			if parent.Err() != nil {
				res.Class = outcome.Cancelled
				return res
			}
			_, _ = io.WriteString(w, "data: {\"error\":{\"code\":\"stream_broken\",\"message\":\"upstream stream interrupted\"}}\n\n")
			_ = rc.Flush()
			return res
		}
	}
}
