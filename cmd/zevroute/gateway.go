package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxPayload = 8 << 20

type attempt struct {
	Target string
	Outcome string
	MS int64
}

type trace struct {
	ID string
	Scene string
	Revision int64
	Attempts []attempt
	Result string
}

type gateway struct {
	current atomic.Pointer[snapshot]
	client *http.Client
	token string
	mu sync.Mutex
	recent []trace
	cooldowns map[string]time.Time
}

func (g *gateway) record(t trace) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.recent) == 50 {
		g.recent = g.recent[1:]
	}
	g.recent = append(g.recent, t)
}

func (g *gateway) cooling(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	until := g.cooldowns[key]
	if time.Now().Before(until) {
		return true
	}
	delete(g.cooldowns, key)
	return false
}

func (g *gateway) cool(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.cooldowns) >= 1024 {
		for target, until := range g.cooldowns {
			if time.Now().After(until) {
				delete(g.cooldowns, target)
			}
		}
	}
	if len(g.cooldowns) < 1024 {
		g.cooldowns[key] = time.Now().Add(5*time.Second)
	}
}

func ordered(candidates []candidate, seed string) []candidate {
	remaining := append([]candidate(nil), candidates...)
	sort.Slice(remaining, func(i, j int) bool { return remaining[i].Target < remaining[j].Target })
	result := make([]candidate, 0, len(candidates))
	for len(remaining) > 0 {
		total := 0
		for _, c := range remaining {
			total += c.Weight
		}
		hash := fnv.New64a()
		fmt.Fprintf(hash, "%s/%d", seed, len(result))
		bucket := int(hash.Sum64() % uint64(total))
		for i, c := range remaining {
			bucket -= c.Weight
			if bucket < 0 {
				result = append(result, c)
				remaining = append(remaining[:i], remaining[i+1:]...)
				break
			}
		}
	}
	return result
}

func respondError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": code}})
}

func (g *gateway) chat(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+g.token)) != 1 {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	snap := g.current.Load()
	if snap == nil {
		respondError(w, http.StatusServiceUnavailable, "configuration_unavailable")
		return
	}
	name := r.Header.Get("X-ZR-Scene")
	policy, exists := snap.Scenes[name]
	if !exists {
		respondError(w, http.StatusBadRequest, "unknown_scene")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPayload))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			respondError(w, http.StatusRequestEntityTooLarge, "request_too_large")
			return
		}
		respondError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(data, &payload) != nil || len(payload["messages"]) == 0 {
		respondError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	var messages []json.RawMessage
	var streaming bool
	if json.Unmarshal(payload["messages"], &messages) != nil || len(messages) == 0 {
		respondError(w, http.StatusBadRequest, "invalid_messages")
		return
	}
	if raw, exists := payload["stream"]; exists && (bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &streaming) != nil) {
		respondError(w, http.StatusBadRequest, "invalid_stream")
		return
	}

	t := trace{ID: rand.Text(), Scene: name, Revision: snap.revision, Result: "routes_exhausted"}
	defer func() { g.record(t) }()
	w.Header().Set("X-Request-ID", t.ID)
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(policy.BudgetMS)*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	calls := 0
	for tierIndex, group := range policy.Tiers {
		reserve := time.Duration(group.ReserveMS)*time.Millisecond
		groupDeadline := deadline.Add(-reserve)
		for _, c := range ordered(group.Candidates, fmt.Sprintf("%s/%s/%d", name, t.ID, tierIndex)) {
			if calls >= policy.MaxAttempts || ctx.Err() != nil || !time.Now().Before(groupDeadline) {
				break
			}
			backend := snap.Targets[c.Target]
			cooldownKey := c.Target + "|" + backend.URL + "|" + backend.Model + "|" + backend.TokenEnv
			if g.cooling(cooldownKey) {
				t.Attempts = append(t.Attempts, attempt{Target: c.Target, Outcome: "cooldown"})
				continue
			}
			token := os.Getenv(backend.TokenEnv)
			if backend.TokenEnv != "" && token == "" {
				t.Attempts = append(t.Attempts, attempt{Target: c.Target, Outcome: "missing_credential"})
				continue
			}
			calls++
			start := time.Now()
			attemptDeadline := minTime(groupDeadline, start.Add(time.Duration(group.TimeoutMS)*time.Millisecond))
			attemptCtx, stop := context.WithDeadline(ctx, attemptDeadline)
			outcome, status := g.call(attemptCtx, w, backend, token, payload, streaming)
			stop()
			t.Attempts = append(t.Attempts, attempt{c.Target, outcome, time.Since(start).Milliseconds()})
			switch outcome {
			case "success", "stream_interrupted":
				t.Result = outcome
				return
			case "rate_limited":
				g.cool(cooldownKey)
			case "unavailable", "ambiguous":
				if status == http.StatusServiceUnavailable {
					g.cool(cooldownKey)
				}
				if !policy.AllowReplay {
					t.Result = outcome
					respondError(w, http.StatusBadGateway, "upstream_outcome_unknown")
					return
				}
			case "terminal":
				t.Result = outcome
				respondError(w, status, "upstream_rejected")
				return
			}
		}
	}
	if r.Context().Err() != nil {
		t.Result = "client_canceled"
		return
	}
	if ctx.Err() != nil {
		t.Result = "deadline_exceeded"
		respondError(w, http.StatusGatewayTimeout, t.Result)
		return
	}
	respondError(w, http.StatusServiceUnavailable, t.Result)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (g *gateway) call(ctx context.Context, w http.ResponseWriter, backend target, token string, payload map[string]json.RawMessage, streaming bool) (string, int) {
	payload["model"], _ = json.Marshal(backend.Model)
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, backend.URL, bytes.NewReader(body))
	if err != nil {
		return "terminal", http.StatusBadGateway
	}
	// Avoid automatic transport replay of requests with a body.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if streaming {
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return "dial_failed", 0
		}
		return "ambiguous", 0
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return "rate_limited", resp.StatusCode
	}
	if resp.StatusCode >= 500 {
		return "unavailable", resp.StatusCode
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 400 || resp.StatusCode == 422 {
			return "terminal", resp.StatusCode
		}
		return "terminal", http.StatusBadGateway
	}
	if streaming {
		media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		reader := bufio.NewReader(resp.Body)
		if media != "text/event-stream" {
			return "ambiguous", 0
		}
		if _, err := reader.Peek(1); err != nil {
			return "ambiguous", 0
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		controller := http.NewResponseController(w)
		buf := make([]byte, 16*1024)
		for {
			n, readErr := reader.Read(buf)
			if n > 0 {
				if _, err := w.Write(buf[:n]); err != nil {
					return "stream_interrupted", 0
				}
				if err := controller.Flush(); err != nil {
					return "stream_interrupted", 0
				}
			}
			if readErr == io.EOF {
				return "success", 0
			}
			if readErr != nil {
				return "stream_interrupted", 0
			}
		}
	}
	result, err := io.ReadAll(io.LimitReader(resp.Body, maxPayload+1))
	var reply struct { Choices []json.RawMessage `json:"choices"` }
	if err != nil || len(result) > maxPayload || json.Unmarshal(result, &reply) != nil || len(reply.Choices) == 0 {
		return "ambiguous", 0
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(result); err != nil {
		return "stream_interrupted", 0
	}
	return "success", 0
}

func newGateway(token string) *gateway {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &gateway{
		token: strings.TrimSpace(token),
		cooldowns: make(map[string]time.Time),
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}
