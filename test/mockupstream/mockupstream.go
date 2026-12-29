// Package mockupstream is a programmable upstream for fallback tests and
// demos. It speaks OpenAI Chat Completions, Anthropic Messages and Gemini
// generateContent, and injects latency, status codes, Retry-After, broken
// streams, invalid JSON and embedded errors, selected per upstream model.
package mockupstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Behavior controls responses for one model.
type Behavior struct {
	Status           int    `json:"status,omitempty"`
	RetryAfter       string `json:"retry_after,omitempty"`
	DelayMS          int    `json:"delay_ms,omitempty"`
	Body             string `json:"body,omitempty"`
	Content          string `json:"content,omitempty"`
	FailFirst        int    `json:"fail_first,omitempty"`
	StreamChunks     int    `json:"stream_chunks,omitempty"`
	ChunkDelayMS     int    `json:"chunk_delay_ms,omitempty"`
	BreakAfterChunks int    `json:"break_after_chunks,omitempty"`
	AbortBeforeBody  bool   `json:"abort_before_body,omitempty"`
	// ErrorBody, when set, replaces Body for non-200 responses.
	ErrorBody string `json:"error_body,omitempty"`
	// Headers are added to every response.
	Headers map[string]string `json:"headers,omitempty"`
	// StreamRaw, when set, is written verbatim as the stream body.
	StreamRaw string `json:"stream_raw,omitempty"`
	// NDJSON frames streams as newline-delimited JSON (one event per line,
	// application/x-ndjson) instead of SSE.
	NDJSON bool `json:"ndjson,omitempty"`
	// KeyStatus overrides Status for a specific bearer token (key-level faults).
	KeyStatus map[string]int `json:"key_status,omitempty"`
	// Keys, when set, are the only accepted tokens; others get 401.
	Keys []string `json:"keys,omitempty"`
	// WrapErrors answers errors with HTTP 200 and an error object in the body,
	// like some relays do.
	WrapErrors bool `json:"wrap_errors,omitempty"`
	// RejectFields answers 400 when the request body has any of these
	// top-level fields (an upstream that does not know a parameter).
	RejectFields []string `json:"reject_fields,omitempty"`
	// NoImages answers 400 to requests carrying images.
	NoImages bool `json:"no_images,omitempty"`
	// NoAudio and NoVideo answer 400 to requests carrying audio or video.
	NoAudio bool `json:"no_audio,omitempty"`
	NoVideo bool `json:"no_video,omitempty"`
	// PromptTokens overrides the reported prompt tokens (default 10) and
	// Cached reports that many of them as read from the prompt cache, in
	// each protocol's own fields (OpenAI streams then end with a usage
	// chunk).
	PromptTokens int `json:"prompt_tokens,omitempty"`
	Cached       int `json:"cached,omitempty"`
}

// prompt is the reported prompt token count.
func (b Behavior) prompt() int {
	if b.PromptTokens > 0 {
		return b.PromptTokens
	}
	return 10
}

// Server is the mock upstream.
type Server struct {
	mu        sync.Mutex
	behaviors map[string]Behavior
	calls     map[string]int
	auths     map[string][]string
	bodies    map[string][]byte
	headers   map[string]http.Header
	urls      map[string]string
	// caches are Gemini cachedContents by name.
	caches     map[string]json.RawMessage
	cacheSeq   int
	cacheFails bool
	// models answer the model list endpoints (nil: a default list).
	models []string
}

type protocol int

const (
	openai protocol = iota
	anthropic
	gemini
	// vertexPredict is the cloud platform's :predict embeddings.
	vertexPredict
)

// New creates a mock with no behaviors (every model answers 200 "ok").
func New() *Server {
	return &Server{behaviors: map[string]Behavior{}, calls: map[string]int{}, auths: map[string][]string{}, bodies: map[string][]byte{}, headers: map[string]http.Header{}, urls: map[string]string{}, caches: map[string]json.RawMessage{}}
}

// SetModels sets what the model list endpoints return.
func (s *Server) SetModels(ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.models = ids
}

// listModels answers GET /v1/models (OpenAI and Anthropic shape) and
// GET /v1beta/models (Gemini shape). The caller is recorded as model
// "_models"; behaviors set for "_models" apply their status.
func (s *Server) listModels(w http.ResponseWriter, r *http.Request, proto protocol) {
	s.mu.Lock()
	ids := s.models
	if ids == nil {
		ids = []string{"m-a", "m-b", "new-model"}
	}
	b := s.behaviors["_models"]
	s.calls["_models"]++
	s.auths["_models"] = append(s.auths["_models"], tokenOf(r))
	s.headers["_models"] = r.Header.Clone()
	s.urls["_models"] = r.URL.RequestURI()
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if b.Status != 0 && b.Status != http.StatusOK {
		w.WriteHeader(b.Status)
		_, _ = io.WriteString(w, `{"error":{"message":"mock models failure"}}`)
		return
	}
	var items []map[string]string
	for _, id := range ids {
		if proto == gemini {
			items = append(items, map[string]string{"name": "models/" + id})
		} else {
			items = append(items, map[string]string{"id": id, "object": "model"})
		}
	}
	if proto == gemini {
		_ = json.NewEncoder(w).Encode(map[string]any{"models": items})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": items})
}

// Set programs the behavior for model.
func (s *Server) Set(model string, b Behavior) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.behaviors[model] = b
}

// Calls returns how many requests model received.
func (s *Server) Calls(model string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[model]
}

// Auths returns the bearer tokens model received, in order (the most recent
// 512 to 1024 once a model has had more).
func (s *Server) Auths(model string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auths[model]...)
}

// LastBody returns the last request body model received.
func (s *Server) LastBody(model string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.bodies[model]...)
}

// LastURL returns the path and query of the last request model received.
func (s *Server) LastURL(model string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.urls[model]
}

// LastHeader returns the last request headers model received.
func (s *Server) LastHeader(model string) http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headers[model].Clone()
}

// Handler serves the three protocol families plus a small admin API:
//
//	POST /v1/chat/completions                       OpenAI
//	POST /v1/messages                               Anthropic
//	POST /v1beta/models/{model}:generateContent     Gemini
//	POST /v1beta/models/{model}:streamGenerateContent?alt=sse
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, openai, "") })
	// Azure style: the model is the deployment in the path.
	mux.HandleFunc("POST /openai/deployments/{model}/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		s.serve(w, r, openai, r.PathValue("model"))
	})
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, anthropic, "") })
	// Model invocation on a cloud platform (SigV4, binary event stream).
	mux.HandleFunc("POST /model/{model}/invoke", s.bedrock(false))
	mux.HandleFunc("POST /model/{model}/invoke-with-response-stream", s.bedrock(true))
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) { s.listModels(w, r, openai) })
	mux.HandleFunc("GET /v1beta/models", func(w http.ResponseWriter, r *http.Request) { s.listModels(w, r, gemini) })
	mux.HandleFunc("POST /v1/embeddings", func(w http.ResponseWriter, r *http.Request) { s.embed(w, r, openai, "") })
	// A non-OpenAI "JSON in, JSON out" API for the generic_json family:
	// {"input": {"prompt", "system"}, "parameters": {...}} answers
	// {"output": {"segments": [{"text"}], "stop": "END"}, "meter": {"in", "out"}}.
	mux.HandleFunc("POST /generic/{model}", s.generic)
	geminiCall := func(w http.ResponseWriter, r *http.Request) {
		model, method, ok := strings.Cut(r.PathValue("call"), ":")
		if ok && method == "batchEmbedContents" {
			s.embed(w, r, gemini, model)
			return
		}
		if ok && method == "predict" && r.PathValue("project") != "" {
			s.embed(w, r, vertexPredict, model)
			return
		}
		if !ok || (method != "generateContent" && method != "streamGenerateContent") {
			http.NotFound(w, r)
			return
		}
		if method == "streamGenerateContent" && r.URL.Query().Get("alt") != "sse" {
			http.Error(w, "mock only streams with alt=sse", http.StatusBadRequest)
			return
		}
		r.Header.Set("X-Mock-Stream", strconv.FormatBool(method == "streamGenerateContent"))
		s.serve(w, r, gemini, model)
	}
	mux.HandleFunc("POST /v1beta/models/{call}", geminiCall)
	// The same API on a cloud platform: project and location in the path.
	mux.HandleFunc("POST /v1/projects/{project}/locations/{location}/publishers/google/models/{call}", geminiCall)
	// Gemini explicit context caches; on the cloud platform they live under
	// the project and location and name the full model resource.
	createCache := func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
			TTL   string `json:"ttl"`
		}
		if json.Unmarshal(raw, &body) != nil || body.Model == "" {
			http.Error(w, `{"error":{"message":"model is required"}}`, http.StatusBadRequest)
			return
		}
		if p := r.PathValue("project"); p != "" {
			want := fmt.Sprintf("projects/%s/locations/%s/publishers/google/models/", p, r.PathValue("location"))
			if !strings.HasPrefix(body.Model, want) {
				http.Error(w, `{"error":{"message":"model must be a full publisher model resource"}}`, http.StatusBadRequest)
				return
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.cacheFails {
			http.Error(w, `{"error":{"message":"cache too small"}}`, http.StatusBadRequest)
			return
		}
		s.cacheSeq++
		name := fmt.Sprintf("cachedContents/c%d", s.cacheSeq)
		if p := r.PathValue("project"); p != "" {
			name = fmt.Sprintf("projects/%s/locations/%s/%s", p, r.PathValue("location"), name)
		}
		s.caches[name] = raw
		ttl, _ := time.ParseDuration(body.TTL)
		_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "model": body.Model, "expireTime": time.Now().Add(ttl).UTC()})
	}
	mux.HandleFunc("POST /v1beta/cachedContents", createCache)
	mux.HandleFunc("POST /v1/projects/{project}/locations/{location}/cachedContents", createCache)
	mux.HandleFunc("PUT /_mock/behaviors/{model}", func(w http.ResponseWriter, r *http.Request) {
		var b Behavior
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.Set(r.PathValue("model"), b)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /_mock/calls", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(s.calls)
	})
	return mux
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, proto protocol, pathModel string) {
	raw, err := io.ReadAll(r.Body)
	var body struct {
		Model          string   `json:"model"`
		Stream         bool     `json:"stream"`
		Temperature    *float64 `json:"temperature"`
		ResponseFormat *struct {
			Type string `json:"type"`
		} `json:"response_format"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err != nil || json.Unmarshal(raw, &body) != nil {
		http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
		return
	}
	token := tokenOf(r)
	switch proto {
	case openai:
		if pathModel != "" {
			body.Model = pathModel
		}
	case anthropic:
		if r.Header.Get("anthropic-version") == "" {
			http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"anthropic-version header is required"}}`, http.StatusBadRequest)
			return
		}
	case gemini:
		body.Model = pathModel
		body.Stream = r.Header.Get("X-Mock-Stream") == "true"
		var cc struct {
			CachedContent    string `json:"cachedContent"`
			GenerationConfig struct {
				ResponseMimeType string `json:"responseMimeType"`
			} `json:"generationConfig"`
		}
		_ = json.Unmarshal(raw, &cc)
		if cc.GenerationConfig.ResponseMimeType == "application/json" {
			body.ResponseFormat = &struct {
				Type string `json:"type"`
			}{"json_object"}
		}
		if cc.CachedContent != "" {
			s.mu.Lock()
			_, ok := s.caches[cc.CachedContent]
			s.mu.Unlock()
			if !ok {
				s.mu.Lock()
				s.calls[body.Model]++
				s.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":404,"message":"CachedContent not found (or permission denied)","status":"NOT_FOUND"}}`)
				return
			}
		}
	}
	s.mu.Lock()
	b := s.behaviors[body.Model]
	s.calls[body.Model]++
	n := s.calls[body.Model]
	// Keep the most recent tokens only: the compose demo runs the mock under steady load.
	if a := s.auths[body.Model]; len(a) >= 1024 {
		s.auths[body.Model] = append(a[:0:0], a[len(a)-512:]...)
	}
	s.auths[body.Model] = append(s.auths[body.Model], token)
	s.bodies[body.Model] = raw
	s.headers[body.Model] = r.Header.Clone()
	s.urls[body.Model] = r.URL.RequestURI()
	s.mu.Unlock()

	if b.DelayMS > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Duration(b.DelayMS) * time.Millisecond):
		}
	}
	if b.AbortBeforeBody {
		panic(http.ErrAbortHandler)
	}
	for k, v := range b.Headers {
		w.Header().Set(k, v)
	}
	status := b.Status
	if ks, ok := b.KeyStatus[token]; ok {
		status = ks
	}
	if b.FailFirst > 0 && n > b.FailFirst {
		status = 0
	}
	errBody := ""
	if len(b.Keys) > 0 && !slices.Contains(b.Keys, token) {
		status, errBody = http.StatusUnauthorized, `{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`
	} else if proto == openai && body.Temperature != nil && (*body.Temperature < 0 || *body.Temperature > 2) {
		status, errBody = http.StatusBadRequest, `{"error":{"message":"temperature must be between 0 and 2","type":"invalid_request_error","param":"temperature"}}`
	}
	if errBody == "" && (len(b.RejectFields) > 0 || b.NoImages || b.NoAudio || b.NoVideo) {
		var top map[string]json.RawMessage
		_ = json.Unmarshal(raw, &top)
		for _, f := range b.RejectFields {
			if _, ok := top[f]; ok {
				status, errBody = http.StatusBadRequest, fmt.Sprintf(`{"error":{"message":"unknown parameter %s","type":"invalid_request_error","param":%q}}`, f, f)
			}
		}
		if b.NoImages && (bytes.Contains(raw, []byte(`"image_url"`)) || bytes.Contains(raw, []byte(`"inlineData"`)) || bytes.Contains(raw, []byte(`"type":"image"`))) {
			status, errBody = http.StatusBadRequest, `{"error":{"message":"this model does not accept images","type":"invalid_request_error"}}`
		}
		if b.NoAudio && (bytes.Contains(raw, []byte(`"input_audio"`)) || bytes.Contains(raw, []byte(`"mimeType":"audio/`))) {
			status, errBody = http.StatusBadRequest, `{"error":{"message":"this model does not accept audio","type":"invalid_request_error"}}`
		}
		if b.NoVideo && (bytes.Contains(raw, []byte(`"video_url"`)) || bytes.Contains(raw, []byte(`"mimeType":"video/`))) {
			status, errBody = http.StatusBadRequest, `{"error":{"message":"this model does not accept video","type":"invalid_request_error"}}`
		}
	}
	if status != 0 && status != http.StatusOK && b.WrapErrors {
		w.Header().Set("Content-Type", "application/json")
		msg := errBody
		if msg == "" {
			msg = fmt.Sprintf(`{"error":{"message":"upstream status %d","code":%d}}`, status, status)
		}
		_, _ = w.Write([]byte(msg))
		return
	}
	if status != 0 && status != http.StatusOK {
		if b.RetryAfter != "" {
			w.Header().Set("Retry-After", b.RetryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		msg := b.Body
		if b.ErrorBody != "" {
			msg = b.ErrorBody
		}
		if errBody != "" {
			msg = errBody
		}
		if msg == "" {
			msg = fmt.Sprintf(`{"error":{"message":"mock status %d"}}`, status)
		}
		_, _ = w.Write([]byte(msg))
		return
	}
	content := b.Content
	if content == "" {
		content = "ok from " + body.Model
		if body.ResponseFormat != nil && body.ResponseFormat.Type != "text" {
			content = `{"ok":true}`
		}
	}
	if proto == openai && len(body.Tools) > 0 && !body.Stream && b.Body == "" {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"mock","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":%q,"arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, body.Model, body.Tools[0].Function.Name)
		return
	}
	if body.Stream {
		s.stream(w, r, proto, body.Model, content, b)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if b.Body != "" {
		_, _ = w.Write([]byte(b.Body))
		return
	}
	text, _ := json.Marshal(content)
	switch proto {
	case openai:
		fmt.Fprintf(w, `{"id":"mock","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%s},"finish_reason":"stop"}],"usage":%s}`, body.Model, text, b.oaUsage())
	case anthropic:
		// input_tokens excludes the cached part on this protocol.
		fmt.Fprintf(w, `{"id":"msg_mock","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":%s}],"stop_reason":"end_turn","usage":{"input_tokens":%d,"output_tokens":5,"cache_read_input_tokens":%d}}`, body.Model, text, b.prompt()-b.Cached, b.Cached)
	case gemini:
		fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":%s}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":%d,"candidatesTokenCount":5,"cachedContentTokenCount":%d},"responseId":"gm_mock"}`, text, b.prompt(), b.Cached)
	}
}

func (b Behavior) oaUsage() string {
	return fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":5,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}`, b.prompt(), b.prompt()+5, b.Cached)
}

func (s *Server) generic(w http.ResponseWriter, r *http.Request) {
	model := r.PathValue("model")
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Input struct {
			Prompt string `json:"prompt"`
			System string `json:"system"`
		} `json:"input"`
		Stream bool `json:"stream"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Input.Prompt == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"input.prompt is required"}}`)
		return
	}
	s.mu.Lock()
	b := s.behaviors[model]
	s.calls[model]++
	s.auths[model] = append(s.auths[model], tokenOf(r))
	s.bodies[model] = raw
	s.urls[model] = r.URL.RequestURI()
	s.headers[model] = r.Header.Clone()
	s.mu.Unlock()
	if b.DelayMS > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Duration(b.DelayMS) * time.Millisecond):
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if b.Status != 0 && b.Status != http.StatusOK {
		w.WriteHeader(b.Status)
		fmt.Fprintf(w, `{"error":{"message":"mock status %d"}}`, b.Status)
		return
	}
	if b.Body != "" {
		_, _ = io.WriteString(w, b.Body)
		return
	}
	content := b.Content
	if content == "" {
		content = "generic " + model + ": " + body.Input.Prompt
	}
	if body.Stream {
		s.genericStream(w, r, content, b)
		return
	}
	half := len(content) / 2
	out, _ := json.Marshal(map[string]any{
		"output": map[string]any{"segments": []map[string]string{{"text": content[:half]}, {"text": content[half:]}}, "stop": "END"},
		"meter":  map[string]int{"in": 7, "out": 3},
	})
	_, _ = w.Write(out)
}

// embed answers embedding requests with deterministic vectors: input i of
// model m gets [i+1, len(text), ...] padded to the requested dimensions
// (default 4). Status, delay and body behaviors apply.
func (s *Server) embed(w http.ResponseWriter, r *http.Request, proto protocol, pathModel string) {
	raw, _ := io.ReadAll(r.Body)
	var texts []string
	dims := 4
	model := pathModel
	switch proto {
	case openai:
		var body struct {
			Model      string          `json:"model"`
			Input      json.RawMessage `json:"input"`
			Dimensions int             `json:"dimensions"`
		}
		if json.Unmarshal(raw, &body) != nil {
			http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
			return
		}
		model = body.Model
		var one string
		if json.Unmarshal(body.Input, &one) == nil {
			texts = []string{one}
		} else if json.Unmarshal(body.Input, &texts) != nil {
			var tokens [][]int
			if json.Unmarshal(body.Input, &tokens) != nil {
				tokens = [][]int{nil}
			}
			texts = make([]string, len(tokens))
		}
		if body.Dimensions > 0 {
			dims = body.Dimensions
		}
	case gemini:
		var body struct {
			Requests []struct {
				Model   string `json:"model"`
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
				OutputDimensionality int `json:"outputDimensionality"`
			} `json:"requests"`
		}
		if json.Unmarshal(raw, &body) != nil || len(body.Requests) == 0 {
			http.Error(w, `{"error":{"code":400,"message":"requests is required"}}`, http.StatusBadRequest)
			return
		}
		for _, q := range body.Requests {
			if q.Model != "models/"+pathModel {
				http.Error(w, `{"error":{"code":400,"message":"model mismatch"}}`, http.StatusBadRequest)
				return
			}
			t := ""
			if len(q.Content.Parts) > 0 {
				t = q.Content.Parts[0].Text
			}
			texts = append(texts, t)
			if q.OutputDimensionality > 0 {
				dims = q.OutputDimensionality
			}
		}
	case vertexPredict:
		var body struct {
			Instances []struct {
				Content  string `json:"content"`
				TaskType string `json:"task_type"`
			} `json:"instances"`
			Parameters struct {
				OutputDimensionality int `json:"outputDimensionality"`
			} `json:"parameters"`
		}
		if json.Unmarshal(raw, &body) != nil || len(body.Instances) == 0 {
			http.Error(w, `{"error":{"code":400,"message":"instances is required"}}`, http.StatusBadRequest)
			return
		}
		for _, q := range body.Instances {
			texts = append(texts, q.Content)
		}
		if body.Parameters.OutputDimensionality > 0 {
			dims = body.Parameters.OutputDimensionality
		}
	}
	s.mu.Lock()
	b := s.behaviors[model]
	s.calls[model]++
	s.auths[model] = append(s.auths[model], tokenOf(r))
	s.bodies[model] = raw
	s.urls[model] = r.URL.RequestURI()
	s.headers[model] = r.Header.Clone()
	s.mu.Unlock()
	if b.DelayMS > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Duration(b.DelayMS) * time.Millisecond):
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if len(b.Keys) > 0 && !slices.Contains(b.Keys, tokenOf(r)) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
		return
	}
	if b.Status != 0 && b.Status != http.StatusOK {
		w.WriteHeader(b.Status)
		fmt.Fprintf(w, `{"error":{"message":"mock status %d"}}`, b.Status)
		return
	}
	if b.Body != "" {
		_, _ = io.WriteString(w, b.Body)
		return
	}
	vec := func(i int, t string) []float64 {
		v := make([]float64, dims)
		v[0] = float64(i + 1)
		if dims > 1 {
			v[1] = float64(len(t))
		}
		for k := 2; k < dims; k++ {
			v[k] = 0.5
		}
		return v
	}
	if proto == vertexPredict {
		preds := []any{}
		for i, t := range texts {
			preds = append(preds, map[string]any{"embeddings": map[string]any{"values": vec(i, t),
				"statistics": map[string]any{"token_count": len(strings.Fields(t)), "truncated": false}}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"predictions": preds})
		return
	}
	if proto == gemini {
		out := struct {
			Embeddings []map[string][]float64 `json:"embeddings"`
		}{}
		for i, t := range texts {
			out.Embeddings = append(out.Embeddings, map[string][]float64{"values": vec(i, t)})
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	type item struct {
		Object    string    `json:"object"`
		Index     int       `json:"index"`
		Embedding []float64 `json:"embedding"`
	}
	data := []item{}
	for i, t := range texts {
		data = append(data, item{"embedding", i, vec(i, t)})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "model": model, "data": data,
		"usage": map[string]int{"prompt_tokens": 3 * len(texts), "total_tokens": 3 * len(texts)}})
}

func (s *Server) stream(rw http.ResponseWriter, r *http.Request, proto protocol, model, content string, b Behavior) {
	var w io.Writer = rw
	if b.NDJSON {
		rw.Header().Set("Content-Type", "application/x-ndjson")
		w = ndjsonWriter{rw}
	} else {
		rw.Header().Set("Content-Type", "text/event-stream")
	}
	rw.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(rw)
	if b.StreamRaw != "" {
		_, _ = io.WriteString(rw, b.StreamRaw)
		return
	}
	if proto == anthropic {
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_mock\",\"model\":%q,\"usage\":{\"input_tokens\":%d,\"cache_read_input_tokens\":%d}}}\n\n", model, b.prompt()-b.Cached, b.Cached)
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		_ = rc.Flush()
	}
	chunks := b.StreamChunks
	if chunks == 0 {
		chunks = 3
	}
	for i := 0; i < chunks; i++ {
		if b.BreakAfterChunks > 0 && i == b.BreakAfterChunks {
			panic(http.ErrAbortHandler)
		}
		if i > 0 && b.ChunkDelayMS > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Duration(b.ChunkDelayMS) * time.Millisecond):
			}
		}
		piece, _ := json.Marshal(fmt.Sprintf("%s[%d]", content, i))
		switch proto {
		case openai:
			fmt.Fprintf(w, "data: {\"id\":\"mock\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", model, piece)
		case anthropic:
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", piece)
		case gemini:
			finish := ""
			if i == chunks-1 {
				finish = `,"finishReason":"STOP"`
			}
			fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":%s}]}%s}],\"usageMetadata\":{\"promptTokenCount\":%d,\"candidatesTokenCount\":%d,\"cachedContentTokenCount\":%d}}\r\n\r\n", piece, finish, b.prompt(), i+1, b.Cached)
		}
		_ = rc.Flush()
	}
	switch proto {
	case openai:
		if b.Cached > 0 || b.PromptTokens > 0 {
			fmt.Fprintf(w, "data: {\"id\":\"mock\",\"model\":%q,\"choices\":[],\"usage\":%s}\n\n", model, b.oaUsage())
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	case anthropic:
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}
	_ = rc.Flush()
}

// ndjsonWriter turns the SSE events written to it into ndjson lines: each
// data payload becomes one line; event names, blank lines and [DONE] go.
type ndjsonWriter struct{ w io.Writer }

func (n ndjsonWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(string(p), "\n") {
		line = strings.TrimRight(line, "\r")
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		if _, err := io.WriteString(n.w, data+"\n"); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// genericStream answers a generic_json request with "stream": true as
// ndjson: {"delta":{"text":...}} lines, then {"done":true,...} with the
// stop reason and usage.
func (s *Server) genericStream(w http.ResponseWriter, r *http.Request, content string, b Behavior) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	if b.StreamRaw != "" {
		_, _ = io.WriteString(w, b.StreamRaw)
		return
	}
	chunks := b.StreamChunks
	if chunks == 0 {
		chunks = 3
	}
	for i := 0; i < chunks; i++ {
		if b.BreakAfterChunks > 0 && i == b.BreakAfterChunks {
			panic(http.ErrAbortHandler)
		}
		if i > 0 && b.ChunkDelayMS > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Duration(b.ChunkDelayMS) * time.Millisecond):
			}
		}
		line, _ := json.Marshal(map[string]any{"delta": map[string]string{"text": fmt.Sprintf("%s[%d]", content, i)}, "done": false})
		_, _ = w.Write(append(line, '\n'))
		_ = rc.Flush()
	}
	_, _ = io.WriteString(w, `{"done":true,"stop":"END","meter":{"in":7,"out":3}}`+"\n")
	_ = rc.Flush()
}

// tokenOf finds the credential wherever a dialect may have put it.
func tokenOf(r *http.Request) string {
	if v := r.Header.Get("Authorization"); v != "" {
		return strings.TrimPrefix(v, "Bearer ")
	}
	for _, h := range []string{"x-api-key", "x-goog-api-key", "api-key", "X-Relay-Key"} {
		if v := r.Header.Get(h); v != "" {
			return v
		}
	}
	return r.URL.Query().Get("key")
}

// Caches returns the Gemini cache objects created so far, by name.
func (s *Server) Caches() map[string]json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]json.RawMessage, len(s.caches))
	for k, v := range s.caches {
		out[k] = v
	}
	return out
}

// DropCaches forgets every cache, as an upstream expiring them would.
func (s *Server) DropCaches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.caches = map[string]json.RawMessage{}
}

// FailCacheCreation makes cache creation fail.
func (s *Server) FailCacheCreation(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheFails = fail
}
