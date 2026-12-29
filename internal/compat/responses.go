package compat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// OpenAI Responses request shapes (stateless subset).

type rsRequest struct {
	Model              string          `json:"model"`
	Instructions       string          `json:"instructions"`
	Input              json.RawMessage `json:"input"`
	MaxOutputTokens    *int            `json:"max_output_tokens"`
	Temperature        *float64        `json:"temperature"`
	TopP               *float64        `json:"top_p"`
	Stream             bool            `json:"stream"`
	Tools              []rsTool        `json:"tools"`
	ToolChoice         json.RawMessage `json:"tool_choice"`
	ParallelToolCalls  *bool           `json:"parallel_tool_calls"`
	PreviousResponseID string          `json:"previous_response_id"`
	Conversation       json.RawMessage `json:"conversation"`
	User               string          `json:"user"`
	Text               *struct {
		Format *struct {
			Type   string          `json:"type"`
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
			Strict *bool           `json:"strict"`
		} `json:"format"`
	} `json:"text"`
	Reasoning *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Native      json.RawMessage `json:"zr_native"`
	CachePrefix json.RawMessage `json:"zr_cache_prefix"`
}

type rsTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict"`
}

type rsItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// function_call / function_call_output
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

type rsPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL string `json:"image_url"`
	FileID   string `json:"file_id"`
	FileData string `json:"file_data"`
	FileURL  string `json:"file_url"`
	Filename string `json:"filename"`
}

func rsParts(raw json.RawMessage) ([]rsPart, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []rsPart{{Type: "input_text", Text: s}}, nil
	}
	var out []rsPart
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("content must be a string or an array of parts")
	}
	return out, nil
}

// DecodeResponses translates a Responses request body into a chat
// completions body. Conversation state is not kept: previous_response_id
// and conversation are rejected.
func DecodeResponses(data []byte) ([]byte, error) {
	var in rsRequest
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, fmt.Errorf("invalid JSON body: %v", err)
	}
	if in.PreviousResponseID != "" || len(in.Conversation) > 0 && string(in.Conversation) != "null" {
		return nil, fmt.Errorf("previous_response_id and conversation are not supported: the gateway keeps no conversation state; send the full input")
	}
	var msgs []map[string]any
	if in.Instructions != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": in.Instructions})
	}
	raw := bytes.TrimSpace(in.Input)
	var items []rsItem
	switch {
	case len(raw) == 0 || string(raw) == "null":
		return nil, fmt.Errorf("input is required")
	case raw[0] == '"':
		items = []rsItem{{Type: "message", Role: "user", Content: raw}}
	default:
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("input must be a string or an array of items")
		}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("input must not be empty")
	}
	// Consecutive function calls belong to one assistant turn.
	var pending map[string]any
	flush := func() {
		if pending != nil {
			msgs = append(msgs, pending)
			pending = nil
		}
	}
	for i, it := range items {
		typ := it.Type
		if typ == "" && it.Role != "" {
			typ = "message"
		}
		switch typ {
		case "message":
			parts, err := rsParts(it.Content)
			if err != nil {
				return nil, fmt.Errorf("input[%d]: %v", i, err)
			}
			switch it.Role {
			case "user", "system", "developer":
				flush()
				var content []map[string]any
				for _, p := range parts {
					switch p.Type {
					case "input_text", "text":
						content = append(content, map[string]any{"type": "text", "text": p.Text})
					case "input_image":
						if p.ImageURL == "" {
							return nil, fmt.Errorf("input[%d]: input_image needs image_url (file_id is not supported)", i)
						}
						content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": p.ImageURL}})
					case "input_file":
						fd := p.FileData
						if fd == "" {
							fd = p.FileURL
						}
						if fd == "" {
							return nil, fmt.Errorf("input[%d]: input_file needs file_data or file_url (file_id is not supported)", i)
						}
						f := map[string]any{"file_data": fd}
						if p.Filename != "" {
							f["filename"] = p.Filename
						}
						content = append(content, map[string]any{"type": "file", "file": f})
					default:
						return nil, fmt.Errorf("input[%d]: content part %q is not supported", i, p.Type)
					}
				}
				role := it.Role
				if role == "developer" {
					role = "system"
				}
				m := map[string]any{"role": role}
				if len(content) == 1 && content[0]["type"] == "text" {
					m["content"] = content[0]["text"]
				} else {
					m["content"] = content
				}
				msgs = append(msgs, m)
			case "assistant":
				flush()
				var texts []string
				for _, p := range parts {
					switch p.Type {
					case "output_text", "input_text", "text":
						texts = append(texts, p.Text)
					case "refusal":
					default:
						return nil, fmt.Errorf("input[%d]: assistant part %q is not supported", i, p.Type)
					}
				}
				pending = map[string]any{"role": "assistant", "content": strings.Join(texts, "")}
			default:
				return nil, fmt.Errorf("input[%d]: role %q is not supported", i, it.Role)
			}
		case "function_call":
			if pending == nil {
				pending = map[string]any{"role": "assistant", "content": nil}
			}
			calls, _ := pending["tool_calls"].([]map[string]any)
			args := it.Arguments
			if args == "" {
				args = "{}"
			}
			pending["tool_calls"] = append(calls, map[string]any{"id": it.CallID, "type": "function", "function": map[string]any{"name": it.Name, "arguments": args}})
		case "function_call_output":
			flush()
			out := ""
			if err := json.Unmarshal(it.Output, &out); err != nil {
				parts, perr := rsParts(it.Output)
				if perr != nil {
					return nil, fmt.Errorf("input[%d]: output must be a string or text parts", i)
				}
				var texts []string
				for _, p := range parts {
					texts = append(texts, p.Text)
				}
				out = strings.Join(texts, "\n")
			}
			msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": it.CallID, "content": out})
		case "reasoning", "item_reference":
			if typ == "item_reference" {
				return nil, fmt.Errorf("input[%d]: item_reference needs stored responses, which the gateway does not keep", i)
			}
		default:
			return nil, fmt.Errorf("input[%d]: item type %q is not supported", i, typ)
		}
	}
	flush()
	out := map[string]any{"messages": msgs}
	if in.Model != "" {
		out["model"] = in.Model
	}
	if in.MaxOutputTokens != nil {
		out["max_tokens"] = *in.MaxOutputTokens
	}
	if in.Temperature != nil {
		out["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		out["top_p"] = *in.TopP
	}
	if in.Stream {
		out["stream"] = true
	}
	if in.User != "" {
		out["user"] = in.User
	}
	if in.ParallelToolCalls != nil {
		out["parallel_tool_calls"] = *in.ParallelToolCalls
	}
	if len(in.Tools) > 0 {
		var tools []map[string]any
		for _, t := range in.Tools {
			if t.Type != "function" {
				return nil, fmt.Errorf("tool type %q is not supported (only function tools)", t.Type)
			}
			fn := map[string]any{"name": t.Name}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if len(t.Parameters) > 0 {
				fn["parameters"] = t.Parameters
			}
			if t.Strict != nil {
				fn["strict"] = *t.Strict
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		out["tools"] = tools
	}
	if tc := bytes.TrimSpace(in.ToolChoice); len(tc) > 0 && string(tc) != "null" {
		var s string
		if json.Unmarshal(tc, &s) == nil {
			out["tool_choice"] = s
		} else {
			var o struct{ Type, Name string }
			if json.Unmarshal(tc, &o) != nil || o.Type != "function" || o.Name == "" {
				return nil, fmt.Errorf("tool_choice must be auto, none, required or a function")
			}
			out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": o.Name}}
		}
	}
	if in.Text != nil && in.Text.Format != nil {
		switch f := in.Text.Format; f.Type {
		case "text", "":
		case "json_object":
			out["response_format"] = map[string]any{"type": "json_object"}
		case "json_schema":
			js := map[string]any{"name": f.Name, "schema": f.Schema}
			if f.Strict != nil {
				js["strict"] = *f.Strict
			}
			out["response_format"] = map[string]any{"type": "json_schema", "json_schema": js}
		default:
			return nil, fmt.Errorf("text.format type %q is not supported", f.Type)
		}
	}
	native := map[string]any{}
	if len(in.Native) > 0 && string(in.Native) != "null" {
		if err := json.Unmarshal(in.Native, &native); err != nil {
			return nil, fmt.Errorf("zr_native must be an object")
		}
	}
	if in.Reasoning != nil && in.Reasoning.Effort != "" {
		native["reasoning_effort"] = in.Reasoning.Effort
	}
	if len(native) > 0 {
		out["zr_native"] = native
	}
	if len(in.CachePrefix) > 0 {
		out["zr_cache_prefix"] = in.CachePrefix
	}
	return json.Marshal(out)
}

func rsErrorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 400 && status < 500:
		return "invalid_request_error"
	}
	return "server_error"
}

// Responses is the OpenAI Responses surface.
var Responses = &Surface{
	Name:   "responses",
	Decode: DecodeResponses,
	Body: func(c Completion, id string) []byte {
		b, _ := json.Marshal(rsResponse(c, id, time.Now().Unix()))
		return b
	},
	Error: func(status int, e GatewayError) []byte {
		b, _ := json.Marshal(map[string]any{"error": map[string]any{
			"type": rsErrorType(status), "code": e.Code, "message": e.Message, "param": nil,
			"retryable": e.Retryable, "request_id": e.RequestID,
		}})
		return b
	},
	NewStream: func(model, id string) StreamTranslator {
		return &rsStream{model: model, id: id, created: time.Now().Unix(), open: -1}
	},
}

func rsMessageItem(id, text, status string) map[string]any {
	return map[string]any{"type": "message", "id": "msg_" + id, "status": status, "role": "assistant",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
}

func rsCallItem(n int, id string, t ToolCall, status string) map[string]any {
	return map[string]any{"type": "function_call", "id": "fc_" + id + "_" + strconv.Itoa(n), "call_id": t.ID,
		"name": t.Name, "arguments": t.Arguments, "status": status}
}

func rsStatus(finish string) (string, any) {
	switch finish {
	case "length":
		return "incomplete", map[string]string{"reason": "max_output_tokens"}
	case "content_filter":
		return "incomplete", map[string]string{"reason": "content_filter"}
	}
	return "completed", nil
}

func rsResponse(c Completion, id string, created int64) map[string]any {
	output := []any{}
	if c.Text != "" {
		output = append(output, rsMessageItem(id, c.Text, "completed"))
	}
	for i, t := range c.Tools {
		output = append(output, rsCallItem(i, id, t, "completed"))
	}
	status, incomplete := rsStatus(c.Finish)
	return map[string]any{
		"id": "resp_" + id, "object": "response", "created_at": created, "status": status,
		"model": c.Model, "output": output, "incomplete_details": incomplete, "error": nil,
		"usage": responsesUsage(c),
	}
}

// rsStream turns chat completion chunks into Responses stream events.
type rsStream struct {
	model, id string
	created   int64
	seq       int
	started   bool
	ended     bool
	// The completion built so far, for the done and completed events.
	c Completion
	// output items in order: -1 for the message, else a tool index.
	items   []int
	open    int // output index of the open item, -1 for none
	textOut int // output index of the message item, when added
	hasText bool
	tools   map[int]int // chunk tool index -> c.Tools index
	toolOut map[int]int // c.Tools index -> output index
}

func (s *rsStream) ev(name string, fields map[string]any) []byte {
	fields["type"] = name
	fields["sequence_number"] = s.seq
	s.seq++
	b, _ := json.Marshal(fields)
	return []byte("event: " + name + "\ndata: " + string(b) + "\n\n")
}

func (s *rsStream) snapshot(status string) map[string]any {
	c := s.c
	if c.Model == "" {
		c.Model = s.model
	}
	r := rsResponse(c, s.id, s.created)
	if status != "" {
		r["status"] = status
		r["incomplete_details"] = nil
		if status == "in_progress" {
			r["output"] = []any{}
		}
	}
	return r
}

func (s *rsStream) start() []byte {
	if s.started {
		return nil
	}
	s.started = true
	var b bytes.Buffer
	b.Write(s.ev("response.created", map[string]any{"response": s.snapshot("in_progress")}))
	b.Write(s.ev("response.in_progress", map[string]any{"response": s.snapshot("in_progress")}))
	return b.Bytes()
}

// closeItem finishes the open output item.
func (s *rsStream) closeItem() []byte {
	if s.open < 0 {
		return nil
	}
	var b bytes.Buffer
	out := s.open
	s.open = -1
	if s.hasText && out == s.textOut {
		item := "msg_" + s.id
		part := map[string]any{"type": "output_text", "text": s.c.Text, "annotations": []any{}}
		b.Write(s.ev("response.output_text.done", map[string]any{"item_id": item, "output_index": out, "content_index": 0, "text": s.c.Text}))
		b.Write(s.ev("response.content_part.done", map[string]any{"item_id": item, "output_index": out, "content_index": 0, "part": part}))
		b.Write(s.ev("response.output_item.done", map[string]any{"output_index": out, "item": rsMessageItem(s.id, s.c.Text, "completed")}))
		return b.Bytes()
	}
	for ti, o := range s.toolOut {
		if o == out {
			t := s.c.Tools[ti]
			item := rsCallItem(ti, s.id, t, "completed")
			b.Write(s.ev("response.function_call_arguments.done", map[string]any{"item_id": item["id"], "output_index": out, "arguments": t.Arguments}))
			b.Write(s.ev("response.output_item.done", map[string]any{"output_index": out, "item": item}))
		}
	}
	return b.Bytes()
}

func (s *rsStream) Chunk(ch Chunk) []byte {
	var b bytes.Buffer
	if ch.Model != "" && s.c.Model == "" {
		s.c.Model = ch.Model
	}
	if ch.InputTokens > 0 {
		s.c.InputTokens = ch.InputTokens
	}
	if ch.OutputTokens > 0 {
		s.c.OutputTokens = ch.OutputTokens
	}
	b.Write(s.start())
	if ch.Text != "" {
		if !s.hasText {
			b.Write(s.closeItem())
			s.hasText, s.textOut = true, len(s.items)
			s.items = append(s.items, -1)
			s.open = s.textOut
			item := "msg_" + s.id
			b.Write(s.ev("response.output_item.added", map[string]any{"output_index": s.textOut, "item": map[string]any{"type": "message", "id": item, "status": "in_progress", "role": "assistant", "content": []any{}}}))
			b.Write(s.ev("response.content_part.added", map[string]any{"item_id": item, "output_index": s.textOut, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}))
		}
		if s.open == s.textOut {
			s.c.Text += ch.Text
			b.Write(s.ev("response.output_text.delta", map[string]any{"item_id": "msg_" + s.id, "output_index": s.textOut, "content_index": 0, "delta": ch.Text}))
		}
	}
	for _, t := range ch.Tools {
		if s.tools == nil {
			s.tools, s.toolOut = map[int]int{}, map[int]int{}
		}
		ti, ok := s.tools[t.Index]
		if !ok {
			b.Write(s.closeItem())
			ti = len(s.c.Tools)
			s.tools[t.Index] = ti
			s.c.Tools = append(s.c.Tools, ToolCall{ID: t.ID, Name: t.Name})
			out := len(s.items)
			s.items = append(s.items, ti)
			s.toolOut[ti] = out
			s.open = out
			item := rsCallItem(ti, s.id, s.c.Tools[ti], "in_progress")
			b.Write(s.ev("response.output_item.added", map[string]any{"output_index": out, "item": item}))
		}
		if t.Arguments != "" && s.open == s.toolOut[ti] {
			s.c.Tools[ti].Arguments += t.Arguments
			b.Write(s.ev("response.function_call_arguments.delta", map[string]any{"item_id": "fc_" + s.id + "_" + strconv.Itoa(ti), "output_index": s.open, "delta": t.Arguments}))
		}
	}
	if ch.Finish != "" {
		s.c.Finish = ch.Finish
	}
	return b.Bytes()
}

func (s *rsStream) End() []byte {
	if s.ended {
		return nil
	}
	s.ended = true
	var b bytes.Buffer
	b.Write(s.start())
	b.Write(s.closeItem())
	r := s.snapshot("")
	name := "response.completed"
	if r["status"] == "incomplete" {
		name = "response.incomplete"
	}
	b.Write(s.ev(name, map[string]any{"response": r}))
	return b.Bytes()
}

func (s *rsStream) Fail(e GatewayError) []byte {
	if s.ended {
		return nil
	}
	s.ended = true
	var b bytes.Buffer
	b.Write(s.start())
	r := s.snapshot("failed")
	r["error"] = map[string]any{"code": e.Code, "message": e.Message}
	b.Write(s.ev("response.failed", map[string]any{"response": r}))
	return b.Bytes()
}

func (s *rsStream) Finished() bool { return s.c.Finish != "" }

// responsesUsage reports usage in the Responses shape.
func responsesUsage(c Completion) map[string]any {
	u := map[string]any{"input_tokens": c.InputTokens, "output_tokens": c.OutputTokens, "total_tokens": c.InputTokens + c.OutputTokens}
	if c.CachedTokens > 0 {
		u["input_tokens_details"] = map[string]int{"cached_tokens": c.CachedTokens}
	}
	return u
}
