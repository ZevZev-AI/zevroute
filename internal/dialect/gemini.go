package dialect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	jsonschema "github.com/ZevZev-AI/zevroute/internal/schema"
)

// geminiFamily translates to the Gemini generateContent API.
type geminiFamily struct{}

type gmPart map[string]any

type gmContent struct {
	Role  string   `json:"role"`
	Parts []gmPart `json:"parts"`
}

func (geminiFamily) build(call Call, stream bool) (string, []byte, http.Header, error) {
	req, err := decodeRequest(call.Req)
	if err != nil {
		return "", nil, nil, err
	}
	msgs := req.Messages
	ref := ""
	if c := call.Cache; c != nil && c.Mode == CacheExplicit && c.Ref != "" {
		// The cached part lives upstream; send only the rest.
		ref = c.Ref
		cached := isCached(msgs, c.Prefix)
		var rest []oaMessage
		for i, m := range msgs {
			if !cached[i] {
				rest = append(rest, m)
			}
		}
		msgs = rest
	}
	system, contents, err := geminiContents(msgs)
	if err != nil {
		return "", nil, nil, err
	}
	if len(contents) == 0 {
		return "", nil, nil, fmt.Errorf("no user or assistant messages")
	}

	body := map[string]any{"contents": contents}
	if ref != "" {
		body["cachedContent"] = ref
	}
	if len(system) > 0 {
		body["systemInstruction"] = map[string]any{"parts": []gmPart{{"text": strings.Join(system, "\n\n")}}}
	}
	gen := map[string]any{}
	if req.Temperature != nil {
		gen["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		gen["topP"] = *req.TopP
	}
	if n, ok := req.maxTokens(); ok && n > 0 {
		gen["maxOutputTokens"] = n
	}
	if s := req.stops(); len(s) > 0 {
		gen["stopSequences"] = s
	}
	if want, schema := req.wantsJSON(); want {
		gen["responseMimeType"] = "application/json"
		if len(schema) > 0 && string(schema) != "null" {
			gen[schemaField(call, schema)] = schema
		}
	} else if call.JSONRequired && len(req.Tools) == 0 {
		gen["responseMimeType"] = "application/json"
	}
	if n, ok := nativeInt(call, "thinking_budget"); ok {
		gen["thinkingConfig"] = map[string]any{"thinkingBudget": n}
	}
	if raw, ok := call.Req.Native["media_resolution"]; ok && call.Target.AllowsNative("media_resolution", call.Req.Features.Native["media_resolution"]) {
		var v string
		if json.Unmarshal(raw, &v) == nil && v != "" {
			v = strings.ToUpper(v)
			if !strings.HasPrefix(v, "MEDIA_RESOLUTION_") {
				v = "MEDIA_RESOLUTION_" + v
			}
			gen["mediaResolution"] = v
		}
	}
	if len(gen) > 0 {
		body["generationConfig"] = gen
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			d := map[string]any{"name": t.Function.Name}
			if t.Function.Description != "" {
				d["description"] = t.Function.Description
			}
			if len(t.Function.Parameters) > 0 && string(t.Function.Parameters) != "null" {
				d["parametersJsonSchema"] = t.Function.Parameters
			}
			decls = append(decls, d)
		}
		body["tools"] = []any{map[string]any{"functionDeclarations": decls}}
		cfg := map[string]any{}
		switch mode, name := req.toolChoice(); mode {
		case "auto":
			cfg["mode"] = "AUTO"
		case "required":
			cfg["mode"] = "ANY"
		case "none":
			cfg["mode"] = "NONE"
		case "function":
			cfg["mode"] = "ANY"
			cfg["allowedFunctionNames"] = []string{name}
		}
		if len(cfg) > 0 {
			body["toolConfig"] = map[string]any{"functionCallingConfig": cfg}
		}
	}
	mergeNative(call, body, "thinking_budget", "media_resolution")

	data, err := json.Marshal(body)
	p := "/models/" + escapeModel(call.Model)
	if stream {
		p += ":streamGenerateContent?alt=sse"
	} else {
		p += ":generateContent"
	}
	return p, data, http.Header{}, err
}

func (geminiFamily) auth() config.DialectAuth {
	return config.DialectAuth{Type: "header", Name: "x-goog-api-key"}
}

func geminiParts(content json.RawMessage) ([]gmPart, error) {
	ps, err := parts(content)
	if err != nil {
		return nil, err
	}
	var out []gmPart
	// explicit is the part's mime_type, which wins over every guess.
	media := func(u, def, explicit string) gmPart {
		if mt, data, ok := dataURL(u); ok {
			return gmPart{"inlineData": map[string]any{"mimeType": or(explicit, mt), "data": data}}
		}
		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "gs://") {
			return gmPart{"fileData": map[string]any{"mimeType": or(explicit, guessMIME(u, def)), "fileUri": u}}
		}
		return gmPart{"inlineData": map[string]any{"mimeType": or(explicit, def), "data": u}}
	}
	for _, p := range ps {
		switch p.Type {
		case "text":
			if p.Text != "" {
				out = append(out, gmPart{"text": p.Text})
			}
		case "image_url":
			if p.ImageURL == nil {
				return nil, fmt.Errorf("image_url part without url")
			}
			out = append(out, media(p.ImageURL.URL, "image/jpeg", p.ImageURL.MIME))
		case "video_url":
			if p.VideoURL == nil {
				return nil, fmt.Errorf("video_url part without url")
			}
			out = append(out, media(p.VideoURL.URL, "video/mp4", p.VideoURL.MIME))
		case "input_audio":
			if p.InputAudio == nil {
				return nil, fmt.Errorf("input_audio part without data")
			}
			out = append(out, gmPart{"inlineData": map[string]any{"mimeType": audioMIME(p.InputAudio.Format), "data": p.InputAudio.Data}})
		case "file":
			if p.File == nil || p.File.FileData == "" {
				return nil, fmt.Errorf("file part needs file_data")
			}
			out = append(out, media(p.File.FileData, guessMIME(p.File.Filename, "application/pdf"), ""))
		default:
			return nil, fmt.Errorf("content part %q is not supported by gemini", p.Type)
		}
	}
	return out, nil
}

func (geminiFamily) classify(status int, h http.Header, body []byte) Result {
	s := string(body)
	if status == http.StatusBadRequest && (strings.Contains(s, "API_KEY_INVALID") || strings.Contains(s, "API key not valid")) {
		return Result{Class: outcome.UpstreamAuth, Status: status, Detail: "api_key_invalid"}
	}
	return classifyStatus(status, h, s)
}

type gmResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text         string `json:"text"`
				Thought      bool   `json:"thought"`
				FunctionCall *struct {
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata *struct {
		Prompt     int `json:"promptTokenCount"`
		Candidates int `json:"candidatesTokenCount"`
		Thoughts   int `json:"thoughtsTokenCount"`
		Cached     int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	ResponseID string          `json:"responseId"`
	Error      json.RawMessage `json:"error"`
}

// usage reads usageMetadata: promptTokenCount includes the cached content.
func (r *gmResponse) usage() Usage {
	m := r.UsageMetadata
	if m == nil {
		return Usage{}
	}
	return Usage{Input: m.Prompt, Output: m.Candidates + m.Thoughts, CachedInput: m.Cached}
}

func geminiFinish(reason string) string {
	switch reason {
	case "", "STOP", "FINISH_REASON_UNSPECIFIED":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "BLOCKLIST", "PROHIBITED_CONTENT", "RECITATION", "SPII", "IMAGE_SAFETY":
		return "content_filter"
	default:
		return "stop"
	}
}

func (geminiFamily) normalize(data []byte, model string) ([]byte, Result) {
	var r gmResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, Result{Class: outcome.InvalidOutput, Detail: "malformed_json"}
	}
	if len(r.Error) > 0 && string(r.Error) != "null" {
		return nil, Result{Class: outcome.Unavailable, Detail: "embedded_error"}
	}
	u := r.usage()
	if r.PromptFeedback != nil && r.PromptFeedback.BlockReason != "" {
		return nil, Result{Class: outcome.ContentFiltered, Detail: "prompt_blocked_" + strings.ToLower(r.PromptFeedback.BlockReason), Usage: Usage{Input: u.Input, CachedInput: u.CachedInput}}
	}
	if len(r.Candidates) == 0 {
		return nil, Result{Class: outcome.InvalidOutput, Detail: "no_candidates"}
	}
	c := r.Candidates[0]
	var b strings.Builder
	var calls []oaToolCall
	for _, p := range c.Content.Parts {
		switch {
		case p.FunctionCall != nil:
			var tc oaToolCall
			tc.ID, tc.Type = "call_"+strconv.Itoa(len(calls)), "function"
			tc.Function.Name = p.FunctionCall.Name
			tc.Function.Arguments = string(p.FunctionCall.Args)
			if tc.Function.Arguments == "" {
				tc.Function.Arguments = "{}"
			}
			calls = append(calls, tc)
		case !p.Thought:
			b.WriteString(p.Text)
		}
	}
	finish := geminiFinish(c.FinishReason)
	if len(calls) > 0 && finish == "stop" {
		finish = "tool_calls"
	}
	return completionJSON(r.ResponseID, model, b.String(), calls, finish, u), Result{Class: outcome.OK, Usage: u}
}

func (geminiFamily) newStream(model string) translator {
	return &geminiStream{ch: newChunker("", model)}
}

type geminiStream struct {
	ch       *chunker
	begun    bool
	refused  bool
	finished bool
	calls    int
}

func (s *geminiStream) event(ev sseEvent) ([][]byte, *Result, bool) {
	var r gmResponse
	if err := json.Unmarshal(ev.data, &r); err != nil {
		return nil, &Result{Class: outcome.InvalidOutput, Detail: "malformed_event"}, false
	}
	if len(r.Error) > 0 && string(r.Error) != "null" {
		res := Result{Class: outcome.Unavailable, Detail: "stream_error_event"}
		if strings.Contains(string(r.Error), "RESOURCE_EXHAUSTED") || strings.Contains(string(r.Error), "UNAVAILABLE") {
			res.Class = outcome.Overloaded
		}
		return nil, &res, false
	}
	if r.ResponseID != "" && s.ch.id == "" {
		s.ch.id = r.ResponseID
	}
	if r.PromptFeedback != nil && r.PromptFeedback.BlockReason != "" {
		if !s.begun {
			s.refused = true
		}
		s.finished = true
		return [][]byte{s.ch.finish("content_filter", nil)}, nil, false
	}
	if len(r.Candidates) == 0 {
		return nil, nil, false
	}
	c := r.Candidates[0]
	var frames [][]byte
	for _, p := range c.Content.Parts {
		switch {
		case p.FunctionCall != nil:
			args := string(p.FunctionCall.Args)
			if args == "" {
				args = "{}"
			}
			frames = append(frames, s.ch.toolStart(s.calls, "call_"+strconv.Itoa(s.calls), p.FunctionCall.Name, args))
			s.calls++
			s.begun = true
		case !p.Thought && p.Text != "":
			frames = append(frames, s.ch.text(p.Text))
			s.begun = true
		}
	}
	if c.FinishReason != "" {
		finish := geminiFinish(c.FinishReason)
		if finish == "content_filter" && !s.begun {
			s.refused = true
		}
		if s.calls > 0 && finish == "stop" {
			finish = "tool_calls"
		}
		var usage *oaUsage
		if u := r.usage(); u.Input+u.Output > 0 {
			usage = u.oa()
		}
		frames = append(frames, s.ch.finish(finish, usage))
		s.finished = true
	}
	return frames, nil, false
}

// Gemini streams end at EOF; a stream without a finishReason was cut short.
func (s *geminiStream) finish() ([][]byte, bool) {
	if !s.finished {
		return nil, false
	}
	return [][]byte{doneFrame}, true
}
func (s *geminiStream) started() bool  { return s.begun }
func (s *geminiStream) filtered() bool { return s.refused }

// geminiContents translates OpenAI messages into a system instruction and
// Gemini contents.
func geminiContents(msgs []oaMessage) ([]string, []gmContent, error) {
	// functionResponse needs the function name; OpenAI only carries the id.
	toolNames := map[string]string{}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			toolNames[tc.ID] = tc.Function.Name
		}
	}
	var system []string
	var contents []gmContent
	add := func(role string, ps ...gmPart) {
		if len(ps) == 0 {
			return
		}
		if n := len(contents); n > 0 && contents[n-1].Role == role {
			contents[n-1].Parts = append(contents[n-1].Parts, ps...)
			return
		}
		contents = append(contents, gmContent{Role: role, Parts: ps})
	}
	for i, m := range msgs {
		switch m.Role {
		case "system", "developer":
			if t := text(m.Content); t != "" {
				system = append(system, t)
			}
		case "user":
			ps, err := geminiParts(m.Content)
			if err != nil {
				return nil, nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			add("user", ps...)
		case "assistant":
			var ps []gmPart
			if t := text(m.Content); t != "" {
				ps = append(ps, gmPart{"text": t})
			}
			for _, tc := range m.ToolCalls {
				args := json.RawMessage(tc.Function.Arguments)
				if !json.Valid(args) {
					args = json.RawMessage("{}")
				}
				ps = append(ps, gmPart{"functionCall": map[string]any{"name": tc.Function.Name, "args": args}})
			}
			add("model", ps...)
		case "tool":
			name := toolNames[m.ToolCallID]
			if name == "" {
				return nil, nil, fmt.Errorf("messages[%d]: tool_call_id %q has no matching tool call", i, m.ToolCallID)
			}
			t := text(m.Content)
			var resp any
			var obj map[string]any
			if json.Unmarshal([]byte(t), &obj) == nil {
				resp = obj
			} else {
				resp = map[string]any{"content": t}
			}
			add("user", gmPart{"functionResponse": map[string]any{"name": name, "response": resp}})
		default:
			return nil, nil, fmt.Errorf("messages[%d]: unsupported role %q", i, m.Role)
		}
	}
	return system, contents, nil
}

// schemaField is where the response schema goes: responseSchema (the
// OpenAPI subset) only when the dialect asks for it and the schema does not
// use additionalProperties, which that field cannot carry.
func schemaField(call Call, s json.RawMessage) string {
	if d := call.Target.Provider.Dialect; d != nil && d.SchemaField == "responseSchema" && !jsonschema.HasKeyword(s, "additionalProperties") {
		return "responseSchema"
	}
	return "responseJsonSchema"
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var emptyText = []byte(`"text":""`)

// dropEmptyGeminiParts removes parts that are only an empty text from the
// final body (native fields and dialect operations included), contents
// left without parts, and a systemInstruction left without parts: the API
// rejects empty text parts.
func dropEmptyGeminiParts(body []byte) ([]byte, error) {
	if !bytes.Contains(body, emptyText) {
		return body, nil
	}
	obj, err := mapping.DecodeObject(body)
	if err != nil {
		return body, nil // not ours to judge; send as rendered
	}
	changed := false
	clean := func(c map[string]any) bool {
		ps, ok := c["parts"].([]any)
		if !ok {
			return true
		}
		kept := ps[:0:0]
		for _, p := range ps {
			if m, ok := p.(map[string]any); ok && len(m) == 1 && m["text"] == "" {
				changed = true
				continue
			}
			kept = append(kept, p)
		}
		c["parts"] = kept
		return len(kept) > 0
	}
	if si, ok := obj["systemInstruction"].(map[string]any); ok && !clean(si) {
		delete(obj, "systemInstruction")
		changed = true
	}
	if cs, ok := obj["contents"].([]any); ok {
		kept := cs[:0:0]
		for _, c := range cs {
			if m, ok := c.(map[string]any); ok && !clean(m) {
				changed = true
				continue
			}
			kept = append(kept, c)
		}
		obj["contents"] = kept
	}
	if !changed {
		return body, nil
	}
	return json.Marshal(obj)
}
