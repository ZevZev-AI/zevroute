package compat

import (
	"bytes"
	"encoding/json"
	"mime"
	"net/http"
	"strings"
)

// Completion is a finished chat completion in neutral form.
type Completion struct {
	Model        string
	Text         string
	Tools        []ToolCall
	Finish       string
	InputTokens  int
	OutputTokens int
	// CachedTokens is the part of InputTokens read from the prompt cache.
	CachedTokens int
}

// ToolCall is one tool call of a completion.
type ToolCall struct{ ID, Name, Arguments string }

// Chunk is one streamed chat completion chunk in neutral form.
type Chunk struct {
	Model        string
	Text         string
	Tools        []ToolDelta
	Finish       string
	InputTokens  int
	OutputTokens int
}

// ToolDelta is a streamed tool call fragment.
type ToolDelta struct {
	Index               int
	ID, Name, Arguments string
}

// GatewayError is the gateway's error object.
type GatewayError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	RequestID string `json:"request_id"`
}

// StreamTranslator turns chunks into the surface's stream events.
type StreamTranslator interface {
	Chunk(Chunk) []byte
	// End closes a stream that finished normally.
	End() []byte
	// Fail closes a stream with an error event.
	Fail(GatewayError) []byte
	// Finished reports whether a finish reason was seen.
	Finished() bool
}

// Surface is one public API shape.
type Surface struct {
	Name string
	// Decode turns the caller's body into a chat completions body.
	Decode func([]byte) ([]byte, error)
	// Body renders a finished completion; id is the gateway request id.
	Body func(c Completion, id string) []byte
	// Error renders an error response body.
	Error func(status int, e GatewayError) []byte
	// NewStream starts a stream translation.
	NewStream func(model, id string) StreamTranslator
}

// Writer sits between the gateway and the caller and rewrites the chat
// completions answer into the surface's shape. Call Close when the
// gateway is done writing.
type Writer struct {
	w       http.ResponseWriter
	s       *Surface
	id      string
	model   string
	status  int
	stream  StreamTranslator
	pending []byte // stream bytes not yet forming a whole event
	buf     bytes.Buffer
}

// NewWriter wraps w. model is the requested model, used until the answer
// names one.
func NewWriter(w http.ResponseWriter, s *Surface, requestID, model string) *Writer {
	return &Writer{w: w, s: s, id: requestID, model: model}
}

func (x *Writer) Header() http.Header { return x.w.Header() }

// Unwrap lets http.ResponseController reach the connection.
func (x *Writer) Unwrap() http.ResponseWriter { return x.w }

func (x *Writer) WriteHeader(code int) {
	if x.status != 0 {
		return
	}
	x.status = code
	media, _, _ := mime.ParseMediaType(x.w.Header().Get("Content-Type"))
	if code == http.StatusOK && media == "text/event-stream" {
		x.stream = x.s.NewStream(x.model, x.id)
		x.w.Header().Del("Content-Length")
		x.w.WriteHeader(code)
	}
}

func (x *Writer) Write(p []byte) (int, error) {
	if x.status == 0 {
		x.WriteHeader(http.StatusOK)
	}
	if x.stream == nil {
		return x.buf.Write(p)
	}
	x.pending = append(x.pending, p...)
	for {
		i := bytes.Index(x.pending, []byte("\n\n"))
		if i < 0 {
			break
		}
		ev := x.pending[:i]
		x.pending = x.pending[i+2:]
		if out := x.event(ev); len(out) > 0 {
			if _, err := x.w.Write(out); err != nil {
				return 0, err
			}
		}
	}
	return len(p), nil
}

// Flush forwards translated stream events.
func (x *Writer) Flush() {
	if x.stream != nil {
		_ = http.NewResponseController(x.w).Flush()
	}
}

func (x *Writer) event(ev []byte) []byte {
	var data [][]byte
	for _, line := range bytes.Split(ev, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("data:")) {
			data = append(data, bytes.TrimSpace(line[len("data:"):]))
		}
	}
	if len(data) == 0 {
		return nil
	}
	payload := bytes.Join(data, []byte("\n"))
	if bytes.Equal(payload, []byte("[DONE]")) {
		return x.stream.End()
	}
	var c oaChunk
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil
	}
	if len(c.Error) > 0 && string(c.Error) != "null" {
		var e GatewayError
		_ = json.Unmarshal(c.Error, &e)
		if e.Code == "" {
			e.Code = "upstream_error"
		}
		if e.Message == "" {
			e.Message = strings.ReplaceAll(e.Code, "_", " ")
		}
		return x.stream.Fail(e)
	}
	return x.stream.Chunk(c.neutral())
}

// Close finishes the response.
func (x *Writer) Close() {
	if x.stream != nil {
		// Some upstreams end without [DONE]; a finish reason is enough.
		var tail []byte
		if x.stream.Finished() {
			tail = x.stream.End()
		} else {
			tail = x.stream.Fail(GatewayError{Code: "stream_broken", Message: "upstream stream interrupted", RequestID: x.id})
		}
		if len(tail) > 0 {
			_, _ = x.w.Write(tail)
			x.Flush()
		}
		return
	}
	if x.status == 0 {
		return // nothing was answered (the caller went away)
	}
	body := x.buf.Bytes()
	if x.status >= 200 && x.status < 300 {
		var c oaCompletion
		if json.Unmarshal(body, &c) == nil && len(c.Choices) > 0 {
			body = x.s.Body(c.neutral(x.model), x.id)
		}
	} else {
		var e struct {
			Error GatewayError `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error.Code != "" {
			if e.Error.RequestID == "" {
				e.Error.RequestID = x.id
			}
			body = x.s.Error(x.status, e.Error)
		}
	}
	h := x.w.Header()
	h.Del("Content-Length")
	h.Set("Content-Type", "application/json")
	x.w.WriteHeader(x.status)
	_, _ = x.w.Write(body)
}

// WriteError answers with a gateway error before any routing happened.
func WriteError(w http.ResponseWriter, s *Surface, status int, e GatewayError) {
	if e.Message == "" {
		e.Message = strings.ReplaceAll(e.Code, "_", " ")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(s.Error(status, e))
}

// Chat completions answer shapes.

type oaCompletion struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content   json.RawMessage `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *oaUsage `json:"usage"`
}

type oaUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// contentText reads a message content that is a string or text parts.
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func (c oaCompletion) neutral(model string) Completion {
	out := Completion{Model: c.Model}
	if out.Model == "" {
		out.Model = model
	}
	ch := c.Choices[0]
	out.Text = contentText(ch.Message.Content)
	out.Finish = ch.FinishReason
	for _, t := range ch.Message.ToolCalls {
		out.Tools = append(out.Tools, ToolCall{ID: t.ID, Name: t.Function.Name, Arguments: t.Function.Arguments})
	}
	if c.Usage != nil {
		out.InputTokens, out.OutputTokens = c.Usage.PromptTokens, c.Usage.CompletionTokens
		if d := c.Usage.PromptTokensDetails; d != nil {
			out.CachedTokens = d.CachedTokens
		}
	}
	return out
}

type oaChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content   *string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *oaUsage        `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func (c oaChunk) neutral() Chunk {
	out := Chunk{Model: c.Model}
	if c.Usage != nil {
		out.InputTokens, out.OutputTokens = c.Usage.PromptTokens, c.Usage.CompletionTokens
	}
	if len(c.Choices) == 0 {
		return out
	}
	ch := c.Choices[0]
	if ch.Delta.Content != nil {
		out.Text = *ch.Delta.Content
	}
	for _, t := range ch.Delta.ToolCalls {
		out.Tools = append(out.Tools, ToolDelta{Index: t.Index, ID: t.ID, Name: t.Function.Name, Arguments: t.Function.Arguments})
	}
	if ch.FinishReason != nil {
		out.Finish = *ch.FinishReason
	}
	return out
}
