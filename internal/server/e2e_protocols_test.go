package server_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

// get walks a decoded JSON value by object keys and array indexes.
func get(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("at %v: not an object: %v", p, v)
			}
			v = m[k]
		case int:
			a, ok := v.([]any)
			if !ok || k >= len(a) {
				t.Fatalf("at %v: not an array or too short: %v", p, v)
			}
			v = a[k]
		}
	}
	return v
}

func decode(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return m
}

const richRequest = `{
  "messages": [
    {"role": "system", "content": "be brief"},
    {"role": "user", "content": [
      {"type": "text", "text": "what is this"},
      {"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0KGgo="}},
      {"type": "image_url", "image_url": {"url": "https://cdn.example.com/cat.webp"}}
    ]},
    {"role": "assistant", "content": null, "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "lookup", "arguments": "{\"q\":\"cat\"}"}}]},
    {"role": "tool", "tool_call_id": "call_1", "content": "{\"found\":true}"}
  ],
  "tools": [{"type": "function", "function": {"name": "lookup", "description": "search", "parameters": {"type": "object", "properties": {"q": {"type": "string"}}}}}],
  "tool_choice": "required",
  "max_tokens": 256,
  "temperature": 0.2,
  "stop": ["END"],
  "zr_native": {"thinking_budget": 1024, "media_resolution": "low"}
}`

func TestAnthropicRequestTranslation(t *testing.T) {
	h := newHarness(t)
	r := h.call("xproto", strings.Replace(richRequest, `, "media_resolution": "low"`, "", 1))
	expect(t, r, 200, "an", "") // the openai target is ineligible (image), so the layer reads L2

	hdr := h.mock.LastHeader("claude-x")
	if hdr.Get("x-api-key") != "anthropic-key" || hdr.Get("anthropic-version") == "" || hdr.Get("Authorization") != "" {
		t.Fatalf("headers = %v", hdr)
	}
	b := decode(t, h.mock.LastBody("claude-x"))
	checks := map[string][2]any{
		"model":         {get(t, b, "model"), "claude-x"},
		"system":        {get(t, b, "system"), "be brief"},
		"max_tokens":    {get(t, b, "max_tokens"), 1280.0}, // raised above the thinking budget
		"stop":          {get(t, b, "stop_sequences", 0), "END"},
		"msg0.role":     {get(t, b, "messages", 0, "role"), "user"},
		"image.base64":  {get(t, b, "messages", 0, "content", 1, "source", "type"), "base64"},
		"image.media":   {get(t, b, "messages", 0, "content", 1, "source", "media_type"), "image/png"},
		"image.url":     {get(t, b, "messages", 0, "content", 2, "source", "url"), "https://cdn.example.com/cat.webp"},
		"tool_use":      {get(t, b, "messages", 1, "content", 0, "type"), "tool_use"},
		"tool_use.in":   {get(t, b, "messages", 1, "content", 0, "input", "q"), "cat"},
		"tool_result":   {get(t, b, "messages", 2, "content", 0, "tool_use_id"), "call_1"},
		"tool.schema":   {get(t, b, "tools", 0, "input_schema", "type"), "object"},
		"tool_choice":   {get(t, b, "tool_choice", "type"), "any"},
		"thinking":      {get(t, b, "thinking", "budget_tokens"), 1024.0},
		"no.temp":       {get(t, b, "temperature"), nil}, // dropped with thinking enabled
		"no.zr_native":  {get(t, b, "zr_native"), nil},
		"no.tool_calls": {get(t, b, "messages", 1, "tool_calls"), nil},
	}
	for name, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %v, want %v", name, c[0], c[1])
		}
	}

	resp := decode(t, []byte(r.body))
	if get(t, resp, "object") != "chat.completion" || get(t, resp, "choices", 0, "message", "content") != "ok from claude-x" ||
		get(t, resp, "choices", 0, "finish_reason") != "stop" || get(t, resp, "usage", "completion_tokens") != 5.0 {
		t.Fatalf("response = %s", r.body)
	}
}

func TestGeminiRequestTranslation(t *testing.T) {
	h := newHarness(t)
	// media_resolution is declared only on gm: an is skipped at L2.
	r := h.call("xproto", richRequest)
	expect(t, r, 200, "gm", "L2")
	if h.mock.Calls("claude-x") != 0 {
		t.Fatal("anthropic target must be skipped")
	}

	if h.mock.LastHeader("gem-x").Get("x-goog-api-key") != "gemini-key" {
		t.Fatalf("headers = %v", h.mock.LastHeader("gem-x"))
	}
	b := decode(t, h.mock.LastBody("gem-x"))
	checks := map[string][2]any{
		"system":       {get(t, b, "systemInstruction", "parts", 0, "text"), "be brief"},
		"c0.role":      {get(t, b, "contents", 0, "role"), "user"},
		"inline.mime":  {get(t, b, "contents", 0, "parts", 1, "inlineData", "mimeType"), "image/png"},
		"file.uri":     {get(t, b, "contents", 0, "parts", 2, "fileData", "fileUri"), "https://cdn.example.com/cat.webp"},
		"file.mime":    {get(t, b, "contents", 0, "parts", 2, "fileData", "mimeType"), "image/webp"},
		"c1.role":      {get(t, b, "contents", 1, "role"), "model"},
		"call.name":    {get(t, b, "contents", 1, "parts", 0, "functionCall", "name"), "lookup"},
		"call.args":    {get(t, b, "contents", 1, "parts", 0, "functionCall", "args", "q"), "cat"},
		"resp.name":    {get(t, b, "contents", 2, "parts", 0, "functionResponse", "name"), "lookup"},
		"resp.body":    {get(t, b, "contents", 2, "parts", 0, "functionResponse", "response", "found"), true},
		"maxOut":       {get(t, b, "generationConfig", "maxOutputTokens"), 256.0},
		"temperature":  {get(t, b, "generationConfig", "temperature"), 0.2},
		"stop":         {get(t, b, "generationConfig", "stopSequences", 0), "END"},
		"thinking":     {get(t, b, "generationConfig", "thinkingConfig", "thinkingBudget"), 1024.0},
		"mediaRes":     {get(t, b, "generationConfig", "mediaResolution"), "MEDIA_RESOLUTION_LOW"},
		"decl":         {get(t, b, "tools", 0, "functionDeclarations", 0, "name"), "lookup"},
		"mode":         {get(t, b, "toolConfig", "functionCallingConfig", "mode"), "ANY"},
		"no.zr_native": {get(t, b, "zr_native"), nil},
	}
	for name, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %v, want %v", name, c[0], c[1])
		}
	}
	resp := decode(t, []byte(r.body))
	if get(t, resp, "choices", 0, "message", "content") != "ok from gem-x" || get(t, resp, "usage", "prompt_tokens") != 10.0 {
		t.Fatalf("response = %s", r.body)
	}
}

func TestToolCallResponsesTranslate(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("claude-x", mockupstream.Behavior{Body: `{"id":"msg_1","type":"message","content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"dog"}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`})
	r := h.call("xproto", text)
	expect(t, r, 200, "an", "none")
	resp := decode(t, []byte(r.body))
	if get(t, resp, "choices", 0, "finish_reason") != "tool_calls" ||
		get(t, resp, "choices", 0, "message", "tool_calls", 0, "id") != "toolu_1" ||
		get(t, resp, "choices", 0, "message", "tool_calls", 0, "function", "arguments") != `{"q":"dog"}` {
		t.Fatalf("anthropic tool response = %s", r.body)
	}

	h.mock.Set("claude-x", mockupstream.Behavior{Status: 529})
	h.mock.Set("gem-x", mockupstream.Behavior{Body: `{"candidates":[{"content":{"parts":[{"text":"hmm","thought":true},{"functionCall":{"name":"lookup","args":{"q":"owl"}}}]},"finishReason":"STOP"}]}`})
	r = h.call("xproto", text)
	expect(t, r, 200, "gm", "L4")
	if got := outcomes(r.trace); got != "an:overloaded gm:ok" { // bare 529 is overload, not an outage
		t.Fatalf("trace = %s", got)
	}
	resp = decode(t, []byte(r.body))
	if get(t, resp, "choices", 0, "finish_reason") != "tool_calls" ||
		get(t, resp, "choices", 0, "message", "tool_calls", 0, "function", "name") != "lookup" ||
		get(t, resp, "choices", 0, "message", "content") != nil {
		t.Fatalf("gemini tool response = %s", r.body)
	}
}

func TestAnthropicOverloadedFallsBackAcrossProtocols(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("claude-x", mockupstream.Behavior{Status: 529, Body: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`})
	h.mock.Set("gem-x", mockupstream.Behavior{Status: 429, Body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`})
	r := h.call("xproto", text)
	expect(t, r, 200, "a", "L4")
	if got := outcomes(r.trace); got != "an:overloaded gm:overloaded a:ok" {
		t.Fatalf("trace = %s", got)
	}
}

func TestGeminiSafetyBlockIsContentFiltered(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("claude-x", mockupstream.Behavior{Status: 500})
	h.mock.Set("gem-x", mockupstream.Behavior{Body: `{"promptFeedback":{"blockReason":"SAFETY"}}`})
	r := h.call("xproto", text)
	if r.status != 422 || !strings.Contains(r.body, "content_filtered") || h.mock.Calls("m-a") != 0 {
		t.Fatalf("status=%d body=%s trace=%s", r.status, r.body, outcomes(r.trace))
	}
	h.mock.Set("gem-x", mockupstream.Behavior{Body: `{"candidates":[{"content":{"parts":[]},"finishReason":"SAFETY"}]}`})
	r = h.call("xproto", text)
	if r.status != 422 {
		t.Fatalf("finishReason SAFETY: status=%d body=%s", r.status, r.body)
	}
}

func TestUntranslatablePartSkipsTarget(t *testing.T) {
	h := newHarness(t)
	// Anthropic has no audio input: the target is skipped, not failed.
	body := `{"messages":[{"role":"user","content":[{"type":"text","text":"x"},{"type":"input_audio","input_audio":{"data":"AAAA","format":"mp3"}}]}]}`
	r := h.call("xproto", body)
	expect(t, r, 200, "gm", "L4")
	if h.mock.Calls("claude-x") != 0 {
		t.Fatal("anthropic must not be called")
	}
	if got := get(t, decode(t, h.mock.LastBody("gem-x")), "contents", 0, "parts", 1, "inlineData", "mimeType"); got != "audio/mpeg" {
		t.Fatalf("audio mime = %v", got)
	}
}

func streamContent(t *testing.T, body string) string {
	t.Helper()
	var b strings.Builder
	done := false
	for _, line := range strings.Split(body, "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if payload == "[DONE]" {
			done = true
			continue
		}
		m := decode(t, []byte(payload))
		if get(t, m, "object") != "chat.completion.chunk" {
			t.Fatalf("not a chunk: %s", payload)
		}
		if c, ok := get(t, m, "choices", 0, "delta").(map[string]any)["content"].(string); ok {
			b.WriteString(c)
		}
	}
	if !done {
		t.Fatalf("stream has no [DONE]: %s", body)
	}
	return b.String()
}

const streamText = `{"stream":true,"messages":[{"role":"user","content":"x"}]}`

func TestAnthropicAndGeminiStreams(t *testing.T) {
	h := newHarness(t)
	r := h.call("xproto", streamText)
	expect(t, r, 200, "an", "none")
	if got := streamContent(t, r.body); got != "ok from claude-x[0]ok from claude-x[1]ok from claude-x[2]" {
		t.Fatalf("anthropic stream content = %q", got)
	}
	if !strings.Contains(r.body, `"finish_reason":"stop"`) || !strings.Contains(r.body, `"role":"assistant"`) {
		t.Fatalf("anthropic stream = %s", r.body)
	}

	h.mock.Set("claude-x", mockupstream.Behavior{Status: 503, RetryAfter: "1"})
	r = h.call("xproto", streamText)
	expect(t, r, 200, "gm", "L4")
	if got := streamContent(t, r.body); got != "ok from gem-x[0]ok from gem-x[1]ok from gem-x[2]" {
		t.Fatalf("gemini stream content = %q", got)
	}
}

func TestStreamErrorBeforeContentFallsBack(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("claude-x", mockupstream.Behavior{StreamRaw: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":1}}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"})
	// Gemini stream cut before any finishReason: a dead stream, also falls back.
	h.mock.Set("gem-x", mockupstream.Behavior{StreamRaw: ": keepalive\n\n"})
	r := h.call("xproto", streamText)
	expect(t, r, 200, "a", "L4")
	if got := outcomes(r.trace); got != "an:overloaded gm:invalid_output a:ok" {
		t.Fatalf("trace = %s", got)
	}
}

func TestGeminiStreamSafetyBeforeContent(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("claude-x", mockupstream.Behavior{Status: 500})
	h.mock.Set("gem-x", mockupstream.Behavior{StreamRaw: "data: {\"candidates\":[{\"content\":{\"parts\":[]},\"finishReason\":\"SAFETY\"}]}\n\n"})
	r := h.call("xproto", streamText)
	if r.status != 422 || h.mock.Calls("m-a") != 0 {
		t.Fatalf("status=%d body=%s trace=%s", r.status, r.body, outcomes(r.trace))
	}
}

func TestGeminiStreamCutAfterContentIsBroken(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("claude-x", mockupstream.Behavior{Status: 500})
	h.mock.Set("gem-x", mockupstream.Behavior{StreamRaw: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"half\"}]}}]}\n\n"})
	r := h.call("xproto", streamText)
	if r.status != 200 || !strings.Contains(r.body, "half") || !strings.Contains(r.body, "stream_broken") || h.mock.Calls("m-a") != 0 {
		t.Fatalf("status=%d body=%s", r.status, r.body)
	}
}
