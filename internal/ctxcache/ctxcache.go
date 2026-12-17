// Package ctxcache decides, per attempt, whether a request uses an upstream
// context cache, and maintains the registry of explicit caches (design §8.2).
//
// The cache is an optimisation only. Registry I/O has a small budget, a
// cache is created asynchronously by one instance at a time (a lease in the
// StateStore) while requests keep sending the full prompt, creation
// failures are remembered for a day, and an upstream that no longer knows a
// reference gets one resend with the full prompt.
package ctxcache

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// Manager holds the registry and creates caches.
type Manager struct {
	// KV is the registry; nil disables explicit caches (markers still apply).
	KV      state.KV
	Client  *dialect.Client
	Metrics *telemetry.Metrics
	Log     *slog.Logger
	Now     func() time.Time
	// IOBudget bounds registry reads and writes on the request path
	// (default 250ms).
	IOBudget time.Duration
	// CreateTimeout bounds one cache creation (default 30s).
	CreateTimeout time.Duration
	// NegativeTTL remembers failed creations (default 24h).
	NegativeTTL time.Duration

	semOnce sync.Once
	sem     chan struct{}
}

// Registry entry states.
const (
	statePending  = "pending"
	stateReady    = "ready"
	stateNegative = "negative"
)

type entry struct {
	State   string    `json:"state"`
	Ref     string    `json:"ref,omitempty"`
	Expires time.Time `json:"expires,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// Handle identifies the registry entry an attempt used.
type Handle struct {
	key string
	raw []byte
}

func (m *Manager) count(target, result string) {
	if m.Metrics != nil {
		m.Metrics.ContextCache.WithLabelValues(target, result).Inc()
	}
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) budget() time.Duration {
	if m.IOBudget > 0 {
		return m.IOBudget
	}
	return 250 * time.Millisecond
}

// Use returns how call should use the context cache (nil: full prompt).
func (m *Manager) Use(ctx context.Context, scene *config.CScene, call dialect.Call) (*dialect.CacheUse, Handle) {
	policy := scene.Cache
	t := call.Target
	if m == nil || policy == nil || !policy.Targets[t.Name] {
		return nil, Handle{}
	}
	mode := dialect.CacheMode(t)
	if mode == "" {
		return nil, Handle{}
	}
	prefix := 0
	if policy.Prefix {
		prefix = call.Req.Features.CachePrefix
	}
	key, tokens, ok := dialect.CachePart(call, mode, prefix)
	if !ok {
		return nil, Handle{}
	}
	if tokens < policy.MinTokens {
		m.count(t.Name, "too_small")
		return nil, Handle{}
	}
	if mode == dialect.CacheMarker {
		m.count(t.Name, "marker")
		return &dialect.CacheUse{Mode: mode, Prefix: prefix}, Handle{}
	}
	if m.KV == nil {
		return nil, Handle{}
	}
	regKey := "ctxcache:" + t.Name + ":" + key
	ioctx, cancel := context.WithTimeout(ctx, m.budget())
	defer cancel()
	raw, found, err := m.KV.GetValue(ioctx, regKey)
	if err != nil {
		m.count(t.Name, "registry_error")
		return nil, Handle{}
	}
	now := m.now()
	var e entry
	if found && json.Unmarshal(raw, &e) != nil {
		found = false
	}
	switch {
	case !found:
		pending, _ := json.Marshal(entry{State: statePending})
		if won, err := m.KV.SetValueNX(ioctx, regKey, pending, m.createTimeout()+5*time.Second); err == nil && won {
			m.create(call, prefix, policy.TTL, regKey)
		}
		m.count(t.Name, "miss")
		return nil, Handle{}
	case e.State == stateNegative:
		m.count(t.Name, "negative")
		return nil, Handle{}
	case e.State != stateReady:
		m.count(t.Name, "pending")
		return nil, Handle{}
	case !now.Before(e.Expires.Add(-5 * time.Second)):
		// About to expire: do not hand it out; refresh it.
		m.refresh(ioctx, call, prefix, policy.TTL, regKey)
		m.count(t.Name, "miss")
		return nil, Handle{}
	}
	if e.Expires.Sub(now) < policy.RefreshBefore {
		m.refresh(ioctx, call, prefix, policy.TTL, regKey)
	}
	m.count(t.Name, "hit")
	return &dialect.CacheUse{Mode: mode, Prefix: prefix, Ref: e.Ref}, Handle{key: regKey, raw: raw}
}

// Invalidate drops an entry the upstream no longer recognises, unless
// another instance has replaced it meanwhile.
func (m *Manager) Invalidate(ctx context.Context, target string, h Handle) {
	if m == nil || m.KV == nil || h.key == "" {
		return
	}
	ioctx, cancel := context.WithTimeout(ctx, m.budget())
	defer cancel()
	if ok, _ := m.KV.DeleteValueIf(ioctx, h.key, h.raw); ok {
		m.count(target, "invalidated")
	}
}

func (m *Manager) createTimeout() time.Duration {
	if m.CreateTimeout > 0 {
		return m.CreateTimeout
	}
	return 30 * time.Second
}

func (m *Manager) refresh(ctx context.Context, call dialect.Call, prefix int, ttl time.Duration, regKey string) {
	if won, err := m.KV.SetValueNX(ctx, regKey+":refresh", []byte("1"), m.createTimeout()+5*time.Second); err == nil && won {
		m.create(call, prefix, ttl, regKey)
	}
}

// create builds the cache in the background; the request does not wait.
func (m *Manager) create(call dialect.Call, prefix int, ttl time.Duration, regKey string) {
	m.semOnce.Do(func() { m.sem = make(chan struct{}, 16) })
	select {
	case m.sem <- struct{}{}:
	default:
		return // too many creations in flight; the lease expires and a later request retries
	}
	go func() {
		defer func() { <-m.sem }()
		ctx, cancel := context.WithTimeout(context.Background(), m.createTimeout())
		defer cancel()
		t := call.Target.Name
		ref, expires, err := m.Client.CreateCache(ctx, call, prefix, ttl)
		var e entry
		var keep time.Duration
		if err != nil {
			neg := m.NegativeTTL
			if neg <= 0 {
				neg = 24 * time.Hour
			}
			e, keep = entry{State: stateNegative, Error: err.Error()}, neg
			m.count(t, "create_failed")
			if m.Log != nil {
				m.Log.Warn("context cache creation failed", "target", t, "error", err)
			}
		} else {
			e, keep = entry{State: stateReady, Ref: ref, Expires: expires}, time.Until(expires)
			m.count(t, "created")
		}
		raw, _ := json.Marshal(e)
		wctx, wcancel := context.WithTimeout(context.Background(), time.Second)
		defer wcancel()
		if keep > 0 {
			_ = m.KV.SetValue(wctx, regKey, raw, keep)
		}
	}()
}
