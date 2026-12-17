// Package mockupstream is a programmable OpenAI-compatible upstream for
// fallback tests and demos: latency, status codes, Retry-After, broken
// streams, invalid JSON and embedded errors, selected per upstream model.
package mockupstream

import (
	"encoding/json"
	"fmt"
	"net/http"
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
	// KeyStatus overrides Status for a specific bearer token (key-level faults).
	KeyStatus map[string]int `json:"key_status,omitempty"`
}

// Server is the mock upstream.
type Server struct {
	mu        sync.Mutex
	behaviors map[string]Behavior
	calls     map[string]int
	auths     map[string][]string
}

// New creates a mock with no behaviors (every model answers 200 "ok").
func New() *Server {
	return &Server{behaviors: map[string]Behavior{}, calls: map[string]int{}, auths: map[string][]string{}}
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

// Auths returns the bearer tokens model received, in order.
func (s *Server) Auths(model string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auths[model]...)
}

// Handler serves /v1/chat/completions plus a small admin API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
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

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	b := s.behaviors[body.Model]
	s.calls[body.Model]++
	n := s.calls[body.Model]
	s.auths[body.Model] = append(s.auths[body.Model], token)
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
	status := b.Status
	if ks, ok := b.KeyStatus[token]; ok {
		status = ks
	}
	if b.FailFirst > 0 && n > b.FailFirst {
		status = 0
	}
	if status != 0 && status != http.StatusOK {
		if b.RetryAfter != "" {
			w.Header().Set("Retry-After", b.RetryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		msg := b.Body
		if msg == "" {
			msg = fmt.Sprintf(`{"error":{"message":"mock status %d"}}`, status)
		}
		_, _ = w.Write([]byte(msg))
		return
	}
	content := b.Content
	if content == "" {
		content = "ok from " + body.Model
	}
	if body.Stream {
		s.stream(w, r, body.Model, content, b)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if b.Body != "" {
		_, _ = w.Write([]byte(b.Body))
		return
	}
	text, _ := json.Marshal(content)
	fmt.Fprintf(w, `{"id":"mock","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%s},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, body.Model, text)
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, model, content string, b Behavior) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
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
		fmt.Fprintf(w, "data: {\"id\":\"mock\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", model, piece)
		_ = rc.Flush()
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	_ = rc.Flush()
}
