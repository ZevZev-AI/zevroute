// Package credential resolves secret references and picks keys from a
// provider's key pool with per-key cooldown.
package credential

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
)

// Key is a resolved credential. Alias is safe to log; Value never is.
type Key struct {
	Alias string
	Value string
	// BaseURL replaces the provider's base_url for requests made with this
	// key ("" keeps it); see config.Provider.KeyBaseURLHosts.
	BaseURL string
}

// SecretSource resolves secret://<id> references (the managed secret store).
type SecretSource interface {
	Lookup(id string) (string, bool)
}

// Pools tracks key cooldowns across requests.
type Pools struct {
	// Secrets resolves secret:// refs; nil means none are available.
	Secrets SecretSource
	// Disabled reports keys taken out of use (disable_key switches, keys
	// the Guard is disabling); nil means none are.
	Disabled func(provider, key string) bool

	mu       sync.Mutex
	cooldown map[string]cooling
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
	return &Pools{cooldown: map[string]cooling{}, cache: map[string]cached{}, rand: rand.IntN}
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
// exclude. Keys whose reference cannot be resolved (a deleted secret, an
// empty variable) are passed over in favour of the rest of the pool.
// Providers without credentials return an empty key.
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
		if exclude[a] || p.off(prov, a) {
			continue
		}
		if c, ok := p.cooldown[prov.Name+"|"+a]; ok && now.Before(c.until) {
			continue
		}
		w := c.Weight
		if w == 0 {
			w = 1
		}
		opts = append(opts, option{i, w})
		total += w
	}
	p.mu.Unlock()
	for len(opts) > 0 {
		p.mu.Lock()
		r := p.rand(total)
		p.mu.Unlock()
		for j, o := range opts {
			r -= o.w
			if r >= 0 {
				continue
			}
			v, err := p.resolve(creds[o.i].Ref, now)
			if err == nil {
				var base string
				if v, base, err = splitKey(prov, v); err == nil {
					return Key{Alias: alias(prov, o.i), Value: v, BaseURL: base}, nil
				}
			}
			total -= o.w
			opts = append(opts[:j], opts[j+1:]...)
			break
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
		if exclude[a] || p.off(prov, a) {
			continue
		}
		if c, ok := p.cooldown[prov.Name+"|"+a]; ok && now.Before(c.until) {
			continue
		}
		return true
	}
	return false
}

func (p *Pools) off(prov *config.CProvider, key string) bool {
	return p.Disabled != nil && p.Disabled(prov.Name, key)
}

// Cooling is one key on cooldown.
type Cooling struct {
	Provider string    `json:"provider"`
	Key      string    `json:"key"`
	Until    time.Time `json:"until"`
}

// Cooldowns lists keys still cooling down at now.
func (p *Pools) Cooldowns(now time.Time) []Cooling {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Cooling
	for k, c := range p.cooldown {
		if c.until.After(now) {
			prov, key, _ := strings.Cut(k, "|")
			out = append(out, Cooling{Provider: prov, Key: key, Until: c.until})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider+out[i].Key < out[j].Provider+out[j].Key })
	return out
}

// cooling is a cooldown. overload: the upstream had too much to do, rather
// than something against the key.
type cooling struct {
	until    time.Time
	overload bool
}

// Cool puts one key on cooldown.
func (p *Pools) Cool(prov *config.CProvider, keyAlias string, d time.Duration, now time.Time) {
	p.cool(prov, keyAlias, cooling{until: now.Add(d)}, now)
}

// CoolOverloaded is Cool after the upstream answered that it is overloaded.
func (p *Pools) CoolOverloaded(prov *config.CProvider, keyAlias string, d time.Duration, now time.Time) {
	p.cool(prov, keyAlias, cooling{until: now.Add(d), overload: true}, now)
}

func (p *Pools) cool(prov *config.CProvider, keyAlias string, c cooling, now time.Time) {
	if keyAlias == "" || !c.until.After(now) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cooldown[prov.Name+"|"+keyAlias] = c
}

// Busy reports whether prov has a key that only cools down from an overload,
// and how long until the first of them is back.
func (p *Pools) Busy(prov *config.CProvider, now time.Time) (wait time.Duration, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range prov.Spec.Credentials {
		a := alias(prov, i)
		c := p.cooldown[prov.Name+"|"+a]
		if d := c.until.Sub(now); c.overload && d > 0 && !p.off(prov, a) && (!ok || d < wait) {
			wait, ok = d, true
		}
	}
	return wait, ok
}

func (p *Pools) resolve(ref string, now time.Time) (string, error) {
	switch {
	case strings.HasPrefix(ref, "secret://"):
		if p.Secrets == nil {
			return "", ErrNoCredential
		}
		v, ok := p.Secrets.Lookup(strings.TrimPrefix(ref, "secret://"))
		if !ok || v == "" {
			return "", ErrNoCredential
		}
		return v, nil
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

// ErrKeyBaseURL means a credential names an address its provider does not
// allow.
var ErrKeyBaseURL = errors.New("credential base_url not allowed")

// splitKey reads a {"key", "base_url"} credential for providers that allow
// one (key_base_url_hosts); any other value is the key itself.
func splitKey(prov *config.CProvider, v string) (key, base string, err error) {
	if len(prov.Spec.KeyBaseURLHosts) == 0 || !strings.HasPrefix(strings.TrimSpace(v), "{") {
		return v, "", nil
	}
	var kv struct {
		Key     *string `json:"key"`
		BaseURL string  `json:"base_url"`
	}
	if json.Unmarshal([]byte(v), &kv) != nil || kv.Key == nil {
		// Some other JSON credential (a service-account file, say).
		return v, "", nil
	}
	if *kv.Key == "" {
		return "", "", ErrNoCredential
	}
	if kv.BaseURL == "" {
		return *kv.Key, "", nil
	}
	if !AllowedBaseURL(prov, kv.BaseURL) {
		return "", "", ErrKeyBaseURL
	}
	return *kv.Key, strings.TrimRight(kv.BaseURL, "/"), nil
}

// AllowedBaseURL reports whether a credential may send prov's requests to
// raw: http(s) without userinfo, query or fragment, with the host of the
// provider's base_url or one listed in key_base_url_hosts.
func AllowedBaseURL(prov *config.CProvider, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	if own, err := url.Parse(prov.Spec.BaseURL); err == nil {
		if u.Scheme == "http" && own.Scheme != "http" {
			return false // no downgrade from an https provider
		}
		if strings.EqualFold(own.Host, u.Host) {
			return true
		}
	}
	host := strings.ToLower(u.Host)
	for _, h := range prov.Spec.KeyBaseURLHosts {
		if h == host || (!strings.Contains(h, ":") && u.Port() == "" && h == strings.ToLower(u.Hostname())) {
			return true
		}
	}
	return false
}

// Resolve resolves one reference (env://, file://, secret://) outside a
// provider's key pool, e.g. object store and preprocessor credentials.
func (p *Pools) Resolve(ref string, now time.Time) (string, error) { return p.resolve(ref, now) }

// ResolveRef resolves a single reference (used for caller tokens).
func ResolveRef(ref string) (string, error) {
	return NewPools().resolve(ref, time.Now())
}
