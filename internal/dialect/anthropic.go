package dialect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// anthropicFamily translates to the Anthropic Messages API.
type anthropicFamily struct{}

const anthropicVersion = "2023-06-01"

// defaultMaxTokens is used when the caller gives none; Messages requires it.
const defaultMaxTokens = 4096

type anBlock map[string]any

type anMessage struct {
	Role    string    `json:"role"`
	Content []anBlock `json:"content"`
}

func (anthropicFamily) build(call Call, stream bool) (string, []byte, http.Header, error) {
	req, err := decodeRequest(call.Req)
	if err != nil {
		return "", nil, nil, err
	}
	var system []string
	var msgs []anMessage
	add := func(role string, blocks ...anBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
			return
		}
		msgs = append(msgs, anMessage{Role: role, Content: blocks})
	}
	marker := call.Cache != nil && call.Cache.Mode == CacheMarker
	// markMsg/markBlock locate the last block of the cached prefix.
	markMsg, markBlock, seen := -1, -1, 0
	for i, m := range req.Messages {
		switch m.Role {
		case "system", "developer":
			if t := text(m.Content); t != "" {
				system = append(system, t)
			}
		case "user":
			blocks, err := anthropicBlocks(m.Content)
			if err != nil {
				return "", nil, nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			add("user", blocks...)
		case "assistant":
			var blocks []anBlock
			if t := text(m.Content); t != "" {
				blocks = append(blocks, anBlock{"type": "text", "text": t})
			}
			for _, tc := range m.ToolCalls {
				input := json.RawMessage(tc.Function.Arguments)
				if !json.Valid(input) {
					input = json.RawMessage("{}")
				}
				blocks = append(blocks, anBlock{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": input})
			}
			add("assistant", blocks...)
		case "tool":
			add("user", anBlock{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": text(m.Content)})
		default:
			return "", nil, nil, fmt.Errorf("messages[%d]: unsupported role %q", i, m.Role)
		}
		if m.Role != "system" && m.Role != "developer" {
			seen++
			if marker && seen == call.Cache.Prefix && len(msgs) > 0 {
				markMsg = len(msgs) - 1
				markBlock = len(msgs[markMsg].Content) - 1
			}
		}
	}
	if len(msgs) == 0 {
		return "", nil, nil, fmt.Errorf("no user or assistant messages")
	}

	body := map[string]any{"model": call.Model, "messages": msgs}
	maxTokens, ok := req.maxTokens()
	if !ok || maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	body["max_tokens"] = maxTokens
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if s := req.stops(); len(s) > 0 {
		body["stop_sequences"] = s
	}
	if want, schema := req.wantsJSON(); want {
		system = append(system, jsonInstruction(schema))
	}
	if len(system) > 0 {
		body["system"] = strings.Join(system, "\n\n")
		if marker {
			body["system"] = []anBlock{{"type": "text", "text": strings.Join(system, "\n\n"), "cache_control": map[string]string{"type": "ephemeral"}}}
		}
	}
	if marker && markMsg >= 0 && markBlock >= 0 {
		msgs[markMsg].Content[markBlock]["cache_control"] = map[string]string{"type": "ephemeral"}
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Function.Parameters
			if len(schema) == 0 || string(schema) == "null" {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tool := map[string]any{"name": t.Function.Name, "input_schema": schema}
			if t.Function.Description != "" {
				tool["description"] = t.Function.Description
			}
			tools = append(tools, tool)
		}
		body["tools"] = tools
		switch mode, name := req.toolChoice(); mode {
		case "auto":
			body["tool_choice"] = map[string]any{"type": "auto"}
		case "required":
			body["tool_choice"] = map[string]any{"type": "any"}
		case "none":
			body["tool_choice"] = map[string]any{"type": "none"}
		case "function":
			body["tool_choice"] = map[string]any{"type": "tool", "name": name}
		}
	}
	if stream {
		body["stream"] = true
	}
	if n, ok := nativeInt(call, "thinking_budget"); ok && n > 0 {
		body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": n}
		// Extended thinking rejects sampling overrides.
		delete(body, "temperature")
		delete(body, "top_p")
		if maxTokens <= n {
			body["max_tokens"] = n + maxTokens
		}
	}
	mergeNative(call, body, "thinking_budget")

	data, err := json.Marshal(body)
	h := http.Header{}
	h.Set("anthropic-version", anthropicVersion)
	return "/messages", data, h, err
}

func (anthropicFamily) auth() config.DialectAuth {
	return config.DialectAuth{Type: "header", Name: "x-api-key"}
}

func anthropicBlocks(content json.RawMessage) ([]anBlock, error) {
	ps, err := parts(content)
	if err != nil {
		return nil, err
	}
	var out []anBlock
	for _, p := range ps {
		switch p.Type {
		case "text":
			if p.Text != "" {
				out = append(out, anBlock{"type": "text", "text": p.Text})
			}
		case "image_url":
			if p.ImageURL == nil {
				return nil, fmt.Errorf("image_url part without url")
			}
			src := anthropicSource(p.ImageURL.URL, "image/jpeg")
			if mt := p.ImageURL.MIME; mt != "" && src["type"] == "base64" {
				src["media_type"] = mt
			}
			out = append(out, anBlock{"type": "image", "source": src})
		case "file":
			if p.File == nil || p.File.FileData == "" {
				return nil, fmt.Errorf("file part needs file_data")
			}
			out = append(out, anBlock{"type": "document", "source": anthropicSource(p.File.FileData, "application/pdf")})
		default:
			return nil, fmt.Errorf("content part %q is not supported by anthropic", p.Type)
		}
	}
	return out, nil
}

func anthropicSource(u, def string) map[string]any {
	if mt, data, ok := dataURL(u); ok {
		return map[string]any{"type": "base64", "media_type": mt, "data": data}
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		// Bare base64 payload.
		return map[string]any{"type": "base64", "media_type": def, "data": u}
	}
	return map[string]any{"type": "url", "url": u}
}

// mergeNative copies allowed native parameters that have no translation
// to the top level of the upstream body.
func mergeNative(call Call, body map[string]any, translated ...string) {
	for k, v := range call.Req.Native {
		if contains(translated, k) || !call.Target.AllowsNative(k, call.Req.Features.Native[k]) {
			continue
		}
		body[k] = v
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (anthropicFamily) classify(status int, h http.Header, body []byte) Result {
	var e struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	switch {
	case status == 529 || e.Error.Type == "overloaded_error":
		return Result{Class: outcome.Overloaded, Status: status, RetryAfter: parseRetryAfter(h.Get("Retry-After")), Detail: "overloaded_error"}
	case e.Error.Type == "authentication_error" || e.Error.Type == "permission_error":
		return Result{Class: outcome.UpstreamAuth, Status: status, Detail: e.Error.Type}
	}
	return classifyStatus(status, h, string(body))
}

type anResponse struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Content []struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	} `json:"content"`
	StopReason string  `json:"stop_reason"`
	Usage      anUsage `json:"usage"`
	Error      *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func anthropicFinish(stop string) string {
	switch stop {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}

func (anthropicFamily) normalize(data []byte, model string) ([]byte, Result) {
	var r anResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, Result{Class: outcome.InvalidOutput, Detail: "malformed_json"}
	}
	if r.Error != nil || r.Type == "error" {
		if r.Error != nil && r.Error.Type == "overloaded_error" {
			return nil, Result{Class: outcome.Overloaded, Detail: "embedded_error"}
		}
		return nil, Result{Class: outcome.Unavailable, Detail: "embedded_error"}
	}
	if r.Type != "message" {
		return nil, Result{Class: outcome.InvalidOutput, Detail: "not_a_message"}
	}
	var b strings.Builder
	var calls []oaToolCall
	for _, c := range r.Content {
		switch c.Type {
		case "text":
			b.WriteString(c.Text)
		case "tool_use":
			var tc oaToolCall
			tc.ID, tc.Type = c.ID, "function"
			tc.Function.Name = c.Name
			tc.Function.Arguments = string(c.Input)
			calls = append(calls, tc)
		}
	}
	u := r.Usage.usage()
	out := completionJSON(r.ID, model, b.String(), calls, anthropicFinish(r.StopReason), u)
	return out, Result{Class: outcome.OK, Usage: u}
}

// anUsage is Anthropic's usage block: input_tokens excludes the cached
// prompt, which is reported apart.
type anUsage struct {
	Input       int `json:"input_tokens"`
	Output      int `json:"output_tokens"`
	CacheRead   int `json:"cache_read_input_tokens"`
	CacheCreate int `json:"cache_creation_input_tokens"`
}

func (a anUsage) usage() Usage {
	return Usage{Input: a.Input + a.CacheRead + a.CacheCreate, Output: a.Output, CachedInput: a.CacheRead, CacheWrite: a.CacheCreate}
}

func (anthropicFamily) newStream(model string) translator {
	return &anthropicStream{ch: newChunker("", model), tools: map[int]int{}}
}

type anthropicStream struct {
	ch      *chunker
	begun   bool
	refused bool
	tools   map[int]int // content block index -> tool call index
	tokens  Usage
}

func (s *anthropicStream) usage() Usage { return s.tokens }

func (s *anthropicStream) event(ev sseEvent) ([][]byte, *Result, bool) {
	var e struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID    string  `json:"id"`
			Usage anUsage `json:"usage"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
			Text string `json:"text"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *anUsage `json:"usage"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(ev.data, &e); err != nil {
		return nil, &Result{Class: outcome.InvalidOutput, Detail: "malformed_event"}, false
	}
	switch e.Type {
	case "message_start":
		s.ch.id = e.Message.ID
		s.tokens = e.Message.Usage.usage()
	case "content_block_start":
		switch e.ContentBlock.Type {
		case "text":
			if e.ContentBlock.Text != "" {
				s.begun = true
				return [][]byte{s.ch.text(e.ContentBlock.Text)}, nil, false
			}
		case "tool_use":
			idx := len(s.tools)
			s.tools[e.Index] = idx
			s.begun = true
			return [][]byte{s.ch.toolStart(idx, e.ContentBlock.ID, e.ContentBlock.Name, "")}, nil, false
		}
	case "content_block_delta":
		switch e.Delta.Type {
		case "text_delta":
			if e.Delta.Text == "" {
				return nil, nil, false
			}
			s.begun = true
			return [][]byte{s.ch.text(e.Delta.Text)}, nil, false
		case "input_json_delta":
			if idx, ok := s.tools[e.Index]; ok && e.Delta.PartialJSON != "" {
				return [][]byte{s.ch.toolArgs(idx, e.Delta.PartialJSON)}, nil, false
			}
		}
	case "message_delta":
		if e.Delta.StopReason == "" {
			return nil, nil, false
		}
		if e.Delta.StopReason == "refusal" && !s.begun {
			s.refused = true
		}
		if e.Usage != nil {
			// message_delta carries the final output count (and, on some
			// versions, the input counts again).
			s.tokens.Output = e.Usage.Output
			if e.Usage.Input+e.Usage.CacheRead+e.Usage.CacheCreate > 0 {
				out := s.tokens.Output
				s.tokens = e.Usage.usage()
				s.tokens.Output = out
			}
		}
		return [][]byte{s.ch.finish(anthropicFinish(e.Delta.StopReason), s.tokens.oa())}, nil, false
	case "message_stop":
		return [][]byte{doneFrame}, nil, true
	case "error":
		r := Result{Class: outcome.Unavailable, Detail: "stream_error_event"}
		if e.Error.Type == "overloaded_error" {
			r.Class = outcome.Overloaded
		}
		return nil, &r, false
	}
	return nil, nil, false
}

// A Messages stream must end with message_stop.
func (s *anthropicStream) finish() ([][]byte, bool) { return nil, false }
func (s *anthropicStream) started() bool            { return s.begun }
func (s *anthropicStream) filtered() bool           { return s.refused }
