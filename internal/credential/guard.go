package credential

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// pendingFor is how long the Guard itself keeps a key out of use after
// asking for it to be disabled, until the switch reaches the watcher.
const pendingFor = time.Minute

// Guard disables keys that keep failing authentication (design §2.9.5): a
// key whose upstream_auth results (401/403, an exhausted balance) reach
// the provider's key_auto_disable threshold with no success in between,
// and no quiet gap longer than the window once its cooldown ended, is
// disabled through Disable, which stores a disable_key switch, until an
// operator deletes it. The rest of the pool keeps serving. A provider's
// last usable key is never disabled: when every key fails at once the
// cause is rarely the keys, and cooldowns already slow the retries.
type Guard struct {
	// Disable stores the decision; nil turns the guard off.
	Disable func(ctx context.Context, provider, key, reason string) error
	// Switched reports keys already disabled by a switch.
	Switched func(provider, key string) bool
	// OnDisable and OnSpared observe decisions (metrics).
	OnDisable func(provider, key string)
	OnSpared  func(provider, key string)
	Log       *slog.Logger
	Now       func() time.Time

	mu      sync.Mutex
	streaks map[string]streak
	pending map[string]time.Time
	wg      sync.WaitGroup
}

// streak counts consecutive failures; it lapses at until (the key's
// cooldown after the last failure plus the window) without another one.
type streak struct {
	n     int
	until time.Time
}

func (g *Guard) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Disabled reports whether provider's key is out of use: disabled by a
// switch or being disabled by this guard. It is what Pools.Disabled uses.
func (g *Guard) Disabled(provider, key string) bool {
	if g == nil {
		return false
	}
	switched := g.Switched != nil && g.Switched(provider, key)
	g.mu.Lock()
	defer g.mu.Unlock()
	id := provider + "|" + key
	at, ok := g.pending[id]
	if switched {
		// The switch arrived: from now on it alone decides, so deleting it
		// restores the key at once.
		if ok {
			delete(g.pending, id)
		}
		return true
	}
	return ok && g.now().Sub(at) < pendingFor
}

// Observe records one sent attempt's outcome on key; cooldown is how long
// the key was cooled for it. Consecutive upstream_auth results count when
// each comes within the window after the key was usable again, so keys
// with long cooldowns (an exhausted balance cools for an hour) still
// reach the threshold.
func (g *Guard) Observe(prov *config.CProvider, key string, class outcome.Class, cooldown time.Duration) {
	if g == nil || g.Disable == nil || key == "" || prov.KeyAutoDisable.Off {
		return
	}
	id := prov.Name + "|" + key
	now := g.now()
	g.mu.Lock()
	switch class {
	case outcome.OK:
		delete(g.streaks, id)
		g.mu.Unlock()
		return
	case outcome.UpstreamAuth:
	default:
		g.mu.Unlock()
		return
	}
	if g.streaks == nil {
		g.streaks, g.pending = map[string]streak{}, map[string]time.Time{}
	}
	s := g.streaks[id]
	if now.After(s.until) {
		s = streak{}
	}
	s.n++
	s.until = now.Add(cooldown + prov.KeyAutoDisable.Window)
	if s.n < prov.KeyAutoDisable.Failures {
		g.streaks[id] = s
		g.mu.Unlock()
		return
	}
	delete(g.streaks, id)
	if at, ok := g.pending[id]; ok && now.Sub(at) < pendingFor {
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()

	if !g.spare(prov, key) {
		if g.Log != nil {
			g.Log.Warn("key keeps failing authentication but is the provider's last usable key; not disabling",
				"provider", prov.Name, "key", key, "failures", s.n)
		}
		if g.OnSpared != nil {
			g.OnSpared(prov.Name, key)
		}
		return
	}
	g.mu.Lock()
	g.pending[id] = now
	g.mu.Unlock()
	reason := fmt.Sprintf("auto: %d consecutive upstream_auth (window %s)", s.n, prov.KeyAutoDisable.Window)
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := g.Disable(ctx, prov.Name, key, reason); err != nil {
			g.mu.Lock()
			delete(g.pending, id)
			g.mu.Unlock()
			if g.Log != nil {
				g.Log.Error("could not disable key", "provider", prov.Name, "key", key, "error", err)
			}
			return
		}
		if g.Log != nil {
			g.Log.Error("key disabled after repeated authentication failures; delete its disable_key switch to restore it",
				"provider", prov.Name, "key", key, "reason", reason)
		}
		if g.OnDisable != nil {
			g.OnDisable(prov.Name, key)
		}
	}()
}

// spare reports whether prov has a usable key besides key.
func (g *Guard) spare(prov *config.CProvider, key string) bool {
	for _, a := range prov.KeyAliases() {
		if a != key && !g.Disabled(prov.Name, a) {
			return true
		}
	}
	return false
}

// Wait waits for disable requests in flight (tests, shutdown).
func (g *Guard) Wait() {
	if g != nil {
		g.wg.Wait()
	}
}
