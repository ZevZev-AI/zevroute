// Package compat lets callers use other public API shapes than OpenAI chat
// completions: it translates their requests into the gateway's canonical
// chat request and the gateway's answer (JSON, SSE stream or error) back
// into their shape. Routing, fallback and everything else are unchanged.
package compat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Anthropic Messages request shapes.

type anRequest struct {
	Model         string          `json:"model"`
	MaxTokens     *int            `json:"max_tokens"`
	System        json.RawMessage `json:"system"`
	Messages      []anMessage     `json:"messages"`
	Stream        bool            `json:"stream"`
	StopSequences []string        `json:"stop_sequences"`
	Temperature   *float64        `json:"temperature"`
	TopP          *float64        `json:"top_p"`
	Tools         []anTool        `json:"tools"`
	ToolChoice    *struct {
		Type                   string `json:"type"`
		Name                   string `json:"name"`
		DisableParallelToolUse bool   `json:"disable_parallel_tool_use"`
	} `json:"tool_choice"`
	Thinking *struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens"`
	} `json:"thinking"`
	Metadata *struct {
		UserID string `json:"user_id"`
	} `json:"metadata"`
	// Gateway extensions pass through.
	Native      json.RawMessage `json:"zr_native"`
	CachePrefix json.RawMessage `json:"zr_cache_prefix"`
}

type anMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anBlock struct {
	Type   string `json:"type"`
	Text   string `json:"text"`
	Source *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
	// tool_use
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
	// tool_result
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func anBlocks(raw json.RawMessage) ([]anBlock, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []anBlock{{Type: "text", Text: s}}, nil
	}
	var out []anBlock
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("content must be a string or an array of blocks")
	}
	return out, nil
}

// sourceURL turns an image or document source into a URL or data URL.
func sourceURL(b anBlock) (string, error) {
	if b.Source == nil {
		return "", fmt.Errorf("%s block needs a source", b.Type)
	}
	switch b.Source.Type {
	case "base64":
		return "data:" + b.Source.MediaType + ";base64," + b.Source.Data, nil
	case "url":
		return b.Source.URL, nil
	}
	return "", fmt.Errorf("%s source type %q is not supported", b.Type, b.Source.Type)
}

// toolResultText flattens a tool_result's content to text.
func toolResultText(raw json.RawMessage) (string, error) {
	bs, err := anBlocks(raw)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, b := range bs {
		if b.Type != "text" {
			return "", fmt.Errorf("tool_result content block %q is not supported", b.Type)
		}
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, "\n"), nil
}

// DecodeMessages translates an Anthropic Messages request body into a chat
// completions body.
func DecodeMessages(data []byte) ([]byte, error) {
	var in anRequest
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, fmt.Errorf("invalid JSON body: %v", err)
	}
	if len(in.Messages) == 0 {
		return nil, fmt.Errorf("messages must not be empty")
	}
	out := map[string]any{}
	if in.Model != "" {
		out["model"] = in.Model
	}
	var msgs []map[string]any
	if sys, err := anBlocks(in.System); err != nil {
		return nil, fmt.Errorf("system: %v", err)
	} else if len(sys) > 0 {
		var texts []string
		for _, b := range sys {
			if b.Type != "text" {
				return nil, fmt.Errorf("system block %q is not supported", b.Type)
			}
			texts = append(texts, b.Text)
		}
		msgs = append(msgs, map[string]any{"role": "system", "content": strings.Join(texts, "\n\n")})
	}
	for i, m := range in.Messages {
		bs, err := anBlocks(m.Content)
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %v", i, err)
		}
		switch m.Role {
		case "user":
			var parts []map[string]any
			for _, b := range bs {
				switch b.Type {
				case "text":
					parts = append(parts, map[string]any{"type": "text", "text": b.Text})
				case "image":
					u, err := sourceURL(b)
					if err != nil {
						return nil, fmt.Errorf("messages[%d]: %v", i, err)
					}
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
				case "document":
					u, err := sourceURL(b)
					if err != nil {
						return nil, fmt.Errorf("messages[%d]: %v", i, err)
					}
					parts = append(parts, map[string]any{"type": "file", "file": map[string]any{"file_data": u}})
				case "tool_result":
					text, err := toolResultText(b.Content)
					if err != nil {
						return nil, fmt.Errorf("messages[%d]: %v", i, err)
					}
					if b.IsError && text == "" {
						text = "error"
					}
					// Tool results answer the previous assistant turn, so
					// they come before the rest of this user turn.
					msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": b.ToolUseID, "content": text})
				default:
					return nil, fmt.Errorf("messages[%d]: content block %q is not supported", i, b.Type)
				}
			}
			if len(parts) > 0 {
				if len(parts) == 1 && parts[0]["type"] == "text" {
					msgs = append(msgs, map[string]any{"role": "user", "content": parts[0]["text"]})
				} else {
					msgs = append(msgs, map[string]any{"role": "user", "content": parts})
				}
			}
		case "assistant":
			var texts []string
			var calls []map[string]any
			for _, b := range bs {
				switch b.Type {
				case "text":
					texts = append(texts, b.Text)
				case "tool_use":
					args := string(b.Input)
					if args == "" || args == "null" {
						args = "{}"
					}
					calls = append(calls, map[string]any{"id": b.ID, "type": "function", "function": map[string]any{"name": b.Name, "arguments": args}})
				case "thinking", "redacted_thinking":
					// Upstream-specific reasoning history is not carried.
				default:
					return nil, fmt.Errorf("messages[%d]: assistant block %q is not supported", i, b.Type)
				}
			}
			am := map[string]any{"role": "assistant"}
			if len(texts) > 0 {
				am["content"] = strings.Join(texts, "")
			} else {
				am["content"] = nil
			}
			if len(calls) > 0 {
				am["tool_calls"] = calls
			}
			msgs = append(msgs, am)
		default:
			return nil, fmt.Errorf("messages[%d]: role must be user or assistant", i)
		}
	}
	out["messages"] = msgs
	if in.MaxTokens != nil {
		out["max_tokens"] = *in.MaxTokens
	}
	if in.Stream {
		out["stream"] = true
	}
	if len(in.StopSequences) > 0 {
		out["stop"] = in.StopSequences
	}
	if in.Temperature != nil {
		out["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		out["top_p"] = *in.TopP
	}
	if in.Metadata != nil && in.Metadata.UserID != "" {
		out["user"] = in.Metadata.UserID
	}
	if len(in.Tools) > 0 {
		var tools []map[string]any
		for _, t := range in.Tools {
			if t.Type != "" && t.Type != "custom" {
				return nil, fmt.Errorf("tool type %q is not supported (only client tools)", t.Type)
			}
			fn := map[string]any{"name": t.Name}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if len(t.InputSchema) > 0 {
				fn["parameters"] = t.InputSchema
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		out["tools"] = tools
	}
	if tc := in.ToolChoice; tc != nil {
		switch tc.Type {
		case "auto", "":
			out["tool_choice"] = "auto"
		case "any":
			out["tool_choice"] = "required"
		case "none":
			out["tool_choice"] = "none"
		case "tool":
			out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": tc.Name}}
		default:
			return nil, fmt.Errorf("tool_choice type %q is not supported", tc.Type)
		}
		if tc.DisableParallelToolUse {
			out["parallel_tool_calls"] = false
		}
	}
	native := map[string]any{}
	if len(in.Native) > 0 && string(in.Native) != "null" {
		if err := json.Unmarshal(in.Native, &native); err != nil {
			return nil, fmt.Errorf("zr_native must be an object")
		}
	}
	if th := in.Thinking; th != nil && th.Type == "enabled" {
		native["thinking_budget"] = th.BudgetTokens
	}
	if len(native) > 0 {
		out["zr_native"] = native
	}
	if len(in.CachePrefix) > 0 {
		out["zr_cache_prefix"] = in.CachePrefix
	}
	return json.Marshal(out)
}

// anStop maps a chat completions finish_reason to a Messages stop_reason.
func anStop(finish string) string {
	switch finish {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "refusal"
	}
	return "end_turn"
}

// anErrorType maps an HTTP status to a Messages error type.
func anErrorType(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable, 529:
		return "overloaded_error"
	}
	return "api_error"
}

// Messages is the Anthropic Messages surface.
var Messages = &Surface{
	Name:   "messages",
	Decode: DecodeMessages,
	Body:   messagesBody,
	Error: func(status int, e GatewayError) []byte {
		b, _ := json.Marshal(map[string]any{
			"type":       "error",
			"error":      map[string]any{"type": anErrorType(status), "message": e.Message, "code": e.Code, "retryable": e.Retryable},
			"request_id": e.RequestID,
		})
		return b
	},
	NewStream: func(model, id string) StreamTranslator { return &anStream{model: model, id: id, block: -1} },
}

func messagesBody(c Completion, id string) []byte {
	content := []map[string]any{}
	if c.Text != "" {
		content = append(content, map[string]any{"type": "text", "text": c.Text})
	}
	for _, t := range c.Tools {
		input := json.RawMessage(t.Arguments)
		if !json.Valid(input) {
			input = json.RawMessage("{}")
		}
		content = append(content, map[string]any{"type": "tool_use", "id": t.ID, "name": t.Name, "input": input})
	}
	b, _ := json.Marshal(map[string]any{
		"id": "msg_" + id, "type": "message", "role": "assistant", "model": c.Model,
		"content": content, "stop_reason": anStop(c.Finish), "stop_sequence": nil,
		"usage": anUsage(c),
	})
	return b
}

// anStream turns chat completion chunks into Messages stream events.
type anStream struct {
	model, id string
	started   bool
	block     int // index of the open content block, -1 when none
	kind      string
	tools     map[int]int // chunk tool_calls index -> block index
	next      int
	finish    string
	in, out   int
	ended     bool
}

func anEvent(name string, v any) []byte {
	b, _ := json.Marshal(v)
	return []byte("event: " + name + "\ndata: " + string(b) + "\n\n")
}

func (s *anStream) start() []byte {
	if s.started {
		return nil
	}
	s.started = true
	return anEvent("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": "msg_" + s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": s.in, "output_tokens": 0},
	}})
}

func (s *anStream) closeBlock() []byte {
	if s.block < 0 {
		return nil
	}
	b := anEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.block})
	s.block, s.kind = -1, ""
	return b
}

func (s *anStream) Chunk(c Chunk) []byte {
	var buf bytes.Buffer
	if c.Model != "" && !s.started {
		s.model = c.Model // prefer the upstream's name, as buffered answers do
	}
	if c.InputTokens > 0 {
		s.in = c.InputTokens
	}
	if c.OutputTokens > 0 {
		s.out = c.OutputTokens
	}
	buf.Write(s.start())
	if c.Text != "" {
		if s.kind != "text" {
			buf.Write(s.closeBlock())
			s.block, s.kind = s.next, "text"
			s.next++
			buf.Write(anEvent("content_block_start", map[string]any{"type": "content_block_start", "index": s.block, "content_block": map[string]any{"type": "text", "text": ""}}))
		}
		buf.Write(anEvent("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.block, "delta": map[string]any{"type": "text_delta", "text": c.Text}}))
	}
	for _, t := range c.Tools {
		if s.tools == nil {
			s.tools = map[int]int{}
		}
		idx, ok := s.tools[t.Index]
		if !ok || t.ID != "" && s.block != idx {
			buf.Write(s.closeBlock())
			idx = s.next
			s.next++
			s.tools[t.Index] = idx
			s.block, s.kind = idx, "tool"
			buf.Write(anEvent("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "tool_use", "id": t.ID, "name": t.Name, "input": map[string]any{}}}))
		}
		if t.Arguments != "" && idx == s.block {
			buf.Write(anEvent("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": t.Arguments}}))
		}
	}
	if c.Finish != "" {
		s.finish = c.Finish
	}
	return buf.Bytes()
}

func (s *anStream) End() []byte {
	if s.ended {
		return nil
	}
	s.ended = true
	var buf bytes.Buffer
	buf.Write(s.start())
	buf.Write(s.closeBlock())
	buf.Write(anEvent("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": anStop(s.finish), "stop_sequence": nil},
		"usage": map[string]int{"output_tokens": s.out}}))
	buf.Write(anEvent("message_stop", map[string]any{"type": "message_stop"}))
	return buf.Bytes()
}

func (s *anStream) Fail(e GatewayError) []byte {
	if s.ended {
		return nil
	}
	s.ended = true
	return anEvent("error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": e.Message, "code": e.Code}})
}

func (s *anStream) Finished() bool { return s.finish != "" }

// anUsage reports usage in Anthropic's shape, where input_tokens excludes
// the prompt read from the cache.
func anUsage(c Completion) map[string]int {
	u := map[string]int{"input_tokens": c.InputTokens - c.CachedTokens, "output_tokens": c.OutputTokens}
	if c.CachedTokens > 0 {
		u["cache_read_input_tokens"] = c.CachedTokens
	}
	return u
}
