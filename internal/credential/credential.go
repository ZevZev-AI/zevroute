// Package credential resolves secret references and picks keys from a
// provider's key pool with per-key cooldown.
package credential

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
)

// Key is a resolved credential. Alias is safe to log; Value never is.
type Key struct {
	Alias string
	Value string
}

// Pools tracks key cooldowns across requests.
type Pools struct {
	mu       sync.Mutex
	cooldown map[string]time.Time
	cache    map[string]cached
	rand     func(n int) int
}

type cached struct {
	value   string
	expires time.Time
}

// SetRand replaces the random source (tests use a deterministic one).
func (p *Pools) SetRand(f func(n int) int) { p.rand = f }

// NewPools creates a pool manager.
func NewPools() *Pools {
	return &Pools{cooldown: map[string]time.Time{}, cache: map[string]cached{}, rand: rand.IntN}
}

func alias(p *config.CProvider, i int) string {
	if a := p.Spec.Credentials[i].Alias; a != "" {
		return a
	}
	return fmt.Sprintf("k%d", i+1)
}

// ErrNoCredential means every key is cooling down or unresolvable.
var ErrNoCredential = fmt.Errorf("no usable credential")

// Pick chooses a key weighted-randomly among keys not cooling down and not in
// exclude. Providers without credentials return an empty key.
func (p *Pools) Pick(prov *config.CProvider, exclude map[string]bool, now time.Time) (Key, error) {
	creds := prov.Spec.Credentials
	if len(creds) == 0 {
		return Key{}, nil
	}
	type option struct {
		i int
		w int
	}
	var opts []option
	total := 0
	p.mu.Lock()
	for i, c := range creds {
		a := alias(prov, i)
		if exclude[a] {
			continue
		}
		if until, ok := p.cooldown[prov.Name+"|"+a]; ok && now.Before(until) {
			continue
		}
		w := c.Weight
		if w == 0 {
			w = 1
		}
		opts = append(opts, option{i, w})
		total += w
	}
	r := 0
	if total > 0 {
		r = p.rand(total)
	}
	p.mu.Unlock()
	for _, o := range opts {
		r -= o.w
		if r < 0 {
			v, err := p.resolve(creds[o.i].Ref, now)
			if err != nil {
				return Key{Alias: alias(prov, o.i)}, ErrNoCredential
			}
			return Key{Alias: alias(prov, o.i), Value: v}, nil
		}
	}
	return Key{}, ErrNoCredential
}

// Available reports whether another key besides exclude could be picked.
func (p *Pools) Available(prov *config.CProvider, exclude map[string]bool, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range prov.Spec.Credentials {
		a := alias(prov, i)
		if exclude[a] {
			continue
		}
		if until, ok := p.cooldown[prov.Name+"|"+a]; ok && now.Before(until) {
			continue
		}
		return true
	}
	return false
}

// Cool puts one key on cooldown.
func (p *Pools) Cool(prov *config.CProvider, keyAlias string, d time.Duration, now time.Time) {
	if keyAlias == "" || d <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cooldown[prov.Name+"|"+keyAlias] = now.Add(d)
}

func (p *Pools) resolve(ref string, now time.Time) (string, error) {
	switch {
	case strings.HasPrefix(ref, "env://"):
		v := strings.TrimSpace(os.Getenv(strings.TrimPrefix(ref, "env://")))
		if v == "" {
			return "", ErrNoCredential
		}
		return v, nil
	case strings.HasPrefix(ref, "file://"):
		p.mu.Lock()
		c, ok := p.cache[ref]
		p.mu.Unlock()
		if ok && now.Before(c.expires) {
			return c.value, nil
		}
		data, err := os.ReadFile(strings.TrimPrefix(ref, "file://"))
		if err != nil {
			return "", ErrNoCredential
		}
		v := strings.TrimSpace(string(data))
		if v == "" {
			return "", ErrNoCredential
		}
		p.mu.Lock()
		p.cache[ref] = cached{value: v, expires: now.Add(30 * time.Second)}
		p.mu.Unlock()
		return v, nil
	}
	return "", ErrNoCredential
}

// ResolveRef resolves a single reference (used for caller tokens).
func ResolveRef(ref string) (string, error) {
	return NewPools().resolve(ref, time.Now())
}
