package dialect

import (
	"encoding/json"
	"fmt"
	"mime"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/request"
)

// OpenAI request shapes read by the translating families.

type oaRequest struct {
	Messages            []oaMessage     `json:"messages"`
	Tools               []oaTool        `json:"tools"`
	ToolChoice          json.RawMessage `json:"tool_choice"`
	Temperature         *float64        `json:"temperature"`
	TopP                *float64        `json:"top_p"`
	MaxTokens           *int            `json:"max_tokens"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	Stop                json.RawMessage `json:"stop"`
	ResponseFormat      *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

type oaMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []oaToolCall    `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"function"`
}

type oaPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL  string `json:"url"`
		MIME string `json:"mime_type"`
	} `json:"image_url"`
	VideoURL *struct {
		URL  string `json:"url"`
		MIME string `json:"mime_type"`
	} `json:"video_url"`
	InputAudio *struct {
		Data   string `json:"data"`
		Format string `json:"format"`
	} `json:"input_audio"`
	File *struct {
		FileData string `json:"file_data"`
		Filename string `json:"filename"`
	} `json:"file"`
}

func decodeRequest(r *request.Request) (*oaRequest, error) {
	raw, err := json.Marshal(r.Body)
	if err != nil {
		return nil, err
	}
	var req oaRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	return &req, nil
}

func (r *oaRequest) maxTokens() (int, bool) {
	if r.MaxCompletionTokens != nil {
		return *r.MaxCompletionTokens, true
	}
	if r.MaxTokens != nil {
		return *r.MaxTokens, true
	}
	return 0, false
}

func (r *oaRequest) stops() []string {
	if len(r.Stop) == 0 || string(r.Stop) == "null" {
		return nil
	}
	var one string
	if json.Unmarshal(r.Stop, &one) == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(r.Stop, &many)
	return many
}

// wantsJSON reports whether the caller asked for JSON output, and the schema
// when one was given.
func (r *oaRequest) wantsJSON() (bool, json.RawMessage) {
	if r.ResponseFormat == nil {
		return false, nil
	}
	switch r.ResponseFormat.Type {
	case "json_object":
		return true, nil
	case "json_schema":
		if r.ResponseFormat.JSONSchema != nil {
			return true, r.ResponseFormat.JSONSchema.Schema
		}
		return true, nil
	}
	return false, nil
}

// toolChoice normalizes tool_choice to mode ("auto", "required", "none") and
// an optional forced function name.
func (r *oaRequest) toolChoice() (mode, name string) {
	if len(r.ToolChoice) == 0 || string(r.ToolChoice) == "null" {
		return "", ""
	}
	if json.Unmarshal(r.ToolChoice, &mode) == nil {
		return mode, ""
	}
	var named struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(r.ToolChoice, &named) == nil && named.Function.Name != "" {
		return "function", named.Function.Name
	}
	return "", ""
}

// parts returns the content as parts; a string becomes one text part.
func parts(content json.RawMessage) ([]oaPart, error) {
	if len(content) == 0 || string(content) == "null" {
		return nil, nil
	}
	var s string
	if json.Unmarshal(content, &s) == nil {
		return []oaPart{{Type: "text", Text: s}}, nil
	}
	var ps []oaPart
	if err := json.Unmarshal(content, &ps); err != nil {
		return nil, fmt.Errorf("content must be a string or an array of parts")
	}
	return ps, nil
}

// text joins the text parts of content.
func text(content json.RawMessage) string {
	ps, _ := parts(content)
	var b strings.Builder
	for _, p := range ps {
		if p.Type == "text" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// dataURL splits "data:<mime>;base64,<data>".
func dataURL(u string) (mimeType, data string, ok bool) {
	rest, found := strings.CutPrefix(u, "data:")
	if !found {
		return "", "", false
	}
	meta, data, found := strings.Cut(rest, ",")
	if !found || !strings.HasSuffix(meta, ";base64") {
		return "", "", false
	}
	return strings.TrimSuffix(meta, ";base64"), data, true
}

// guessMIME infers a MIME type from a URL path, falling back to def.
func guessMIME(u, def string) string {
	p := u
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	if t := mime.TypeByExtension(strings.ToLower(path.Ext(p))); t != "" {
		t, _, _ = strings.Cut(t, ";")
		return t
	}
	return def
}

func audioMIME(format string) string {
	switch format {
	case "mp3":
		return "audio/mpeg"
	case "":
		return "audio/wav"
	default:
		return "audio/" + format
	}
}

// jsonInstruction is appended to the system prompt for families without a
// native JSON mode.
func jsonInstruction(schema json.RawMessage) string {
	s := "Respond with a single valid JSON value and nothing else."
	if len(schema) > 0 && string(schema) != "null" {
		s += " The JSON must conform to this JSON Schema: " + string(schema)
	}
	return s
}

// nativeInt reads an integer native parameter allowed for the target.
func nativeInt(call Call, key string) (int, bool) {
	raw, ok := call.Req.Native[key]
	if !ok || !call.Target.AllowsNative(key, call.Req.Features.Native[key]) {
		return 0, false
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

// OpenAI response shapes produced by the translating families.

type oaChoiceMessage struct {
	Role      string       `json:"role"`
	Content   *string      `json:"content"`
	ToolCalls []oaToolCall `json:"tool_calls,omitempty"`
}

type oaUsage struct {
	PromptTokens        int              `json:"prompt_tokens"`
	CompletionTokens    int              `json:"completion_tokens"`
	TotalTokens         int              `json:"total_tokens"`
	PromptTokensDetails *oaPromptDetails `json:"prompt_tokens_details,omitempty"`
}

type oaPromptDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// usage converts an OpenAI usage object.
func (o *oaUsage) usage() Usage {
	if o == nil {
		return Usage{}
	}
	u := Usage{Input: o.PromptTokens, Output: o.CompletionTokens}
	if o.PromptTokensDetails != nil {
		u.CachedInput = o.PromptTokensDetails.CachedTokens
	}
	return u
}

// completionID is used when the upstream returns no response id.
func completionID(id string) string {
	if id != "" {
		return id
	}
	return "chatcmpl-zr" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func completionJSON(id, model, content string, calls []oaToolCall, finish string, u Usage) []byte {
	id = completionID(id)
	msg := oaChoiceMessage{Role: "assistant", ToolCalls: calls}
	if content != "" || len(calls) == 0 {
		msg.Content = &content
	}
	b, _ := json.Marshal(map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
		"usage":   u.oa(),
	})
	return b
}

// chunker builds OpenAI chat.completion.chunk frames for one stream.
type chunker struct {
	id, model string
	created   int64
	roleSent  bool
}

func newChunker(id, model string) *chunker {
	return &chunker{id: id, model: model, created: time.Now().Unix()}
}

func (c *chunker) chunk(delta map[string]any, finish *string, usage *oaUsage) []byte {
	// The id is fixed by the first frame; upstreams may report theirs later.
	c.id = completionID(c.id)
	if !c.roleSent && finish == nil {
		delta["role"] = "assistant"
		c.roleSent = true
	}
	m := map[string]any{
		"id":      c.id,
		"object":  "chat.completion.chunk",
		"created": c.created,
		"model":   c.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	if usage != nil {
		m["usage"] = usage
	}
	return frame(m)
}

func (c *chunker) text(s string) []byte {
	return c.chunk(map[string]any{"content": s}, nil, nil)
}

func (c *chunker) toolStart(index int, id, name, args string) []byte {
	return c.chunk(map[string]any{"tool_calls": []any{map[string]any{
		"index": index, "id": id, "type": "function",
		"function": map[string]any{"name": name, "arguments": args},
	}}}, nil, nil)
}

func (c *chunker) toolArgs(index int, args string) []byte {
	return c.chunk(map[string]any{"tool_calls": []any{map[string]any{
		"index": index, "function": map[string]any{"arguments": args},
	}}}, nil, nil)
}

func (c *chunker) finish(reason string, usage *oaUsage) []byte {
	return c.chunk(map[string]any{}, &reason, usage)
}
