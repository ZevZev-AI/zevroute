// Package ops implements operational switches: short-lived, audited
// overrides that take effect without a release and expire on their own.
package ops

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/kv"
)

// SwitchesPrefix is where switches live under the release prefix.
const SwitchesPrefix = "/ops/switches/"

// Type is a switch kind.
type Type string

// Switch kinds.
const (
	DisableTarget   Type = "disable_target"
	DisableProvider Type = "disable_provider"
	DisableModel    Type = "disable_model"
	PauseStage      Type = "pause_stage"
	ForceTarget     Type = "force_target"
	ScaleWeight     Type = "scale_weight"
	// DisableKey takes one key of a provider's pool out of use. The
	// gateway sets it (without expiry) for keys that keep failing
	// authentication; deleting it restores the key.
	DisableKey Type = "disable_key"
)

// Types lists every kind.
var Types = []Type{DisableTarget, DisableProvider, DisableModel, PauseStage, ForceTarget, ScaleWeight, DisableKey}

// FailMode says what a switch does when the instance has lost the store.
type FailMode string

// Fail modes.
const (
	// FailClosed keeps the switch in force while the store is unreachable
	// (default for disable and pause switches).
	FailClosed FailMode = "fail_closed"
	// FailOpen drops the switch while the store is unreachable, returning to
	// the release's policy (default for force and scale switches).
	FailOpen FailMode = "fail_open"
)

// Limits on TTLs.
const (
	DefaultTTL = 2 * time.Hour
	MaxTTL     = 7 * 24 * time.Hour
)

// Switch is one operational override.
type Switch struct {
	ID        string     `json:"id"`
	Type      Type       `json:"type"`
	Scene     string     `json:"scene,omitempty"`
	Stage     string     `json:"stage,omitempty"`
	Target    string     `json:"target,omitempty"`
	Provider  string     `json:"provider,omitempty"`
	Model     string     `json:"model,omitempty"` // glob on the target's upstream model
	Key       string     `json:"key,omitempty"`   // key alias (disable_key)
	Factor    float64    `json:"factor,omitempty"`
	Exclusive bool       `json:"exclusive,omitempty"`
	FailMode  FailMode   `json:"fail_mode,omitempty"`
	Reason    string     `json:"reason"`
	Ticket    string     `json:"ticket,omitempty"`
	By        string     `json:"by,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"` // nil: no TTL
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// NewID returns a fresh switch id.
func NewID(now time.Time) string {
	var r [3]byte
	_, _ = rand.Read(r[:])
	return "sw-" + now.UTC().Format("20060102") + "-" + hex.EncodeToString(r[:])
}

// KeySwitchID is the id of the disable_key switch the gateway sets for
// provider's key; every instance uses the same one.
func KeySwitchID(provider, key string) string {
	sum := sha256.Sum256([]byte(provider + "|" + key))
	return "key-" + hex.EncodeToString(sum[:8])
}

// Mode returns the effective fail mode.
func (s *Switch) Mode() FailMode {
	if s.FailMode != "" {
		return s.FailMode
	}
	if s.Type == ForceTarget || s.Type == ScaleWeight {
		return FailOpen
	}
	return FailClosed
}

// Validate checks the switch on its own.
func (s *Switch) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if !idPattern.MatchString(s.ID) {
		add("invalid id %q", s.ID)
	}
	if strings.TrimSpace(s.Reason) == "" {
		add("reason is required")
	}
	need := func(field, v string) {
		if v == "" {
			add("%s needs %s", s.Type, field)
		}
	}
	forbid := func(field string, set bool) {
		if set {
			add("%s does not take %s", s.Type, field)
		}
	}
	switch s.Type {
	case DisableTarget:
		need("target", s.Target)
		forbid("provider", s.Provider != "")
		forbid("model", s.Model != "")
	case DisableProvider:
		need("provider", s.Provider)
		forbid("target", s.Target != "")
		forbid("model", s.Model != "")
	case DisableModel:
		need("model", s.Model)
		forbid("target", s.Target != "")
		if _, err := path.Match(s.Model, ""); err != nil {
			add("model %q is not a valid glob", s.Model)
		}
	case PauseStage:
		need("scene", s.Scene)
		need("stage", s.Stage)
		forbid("target", s.Target != "")
	case ForceTarget:
		need("scene", s.Scene)
		need("target", s.Target)
	case DisableKey:
		need("provider", s.Provider)
		need("key", s.Key)
		forbid("scene", s.Scene != "")
		forbid("target", s.Target != "")
		forbid("model", s.Model != "")
	case ScaleWeight:
		need("target", s.Target)
		if s.Factor <= 0 || s.Factor > 10 {
			add("scale_weight factor must be in (0, 10] (use disable_target to remove a target)")
		}
	default:
		add("unknown type %q", s.Type)
	}
	if s.Type != DisableKey && s.Key != "" {
		add("%s does not take key", s.Type)
	}
	if s.Type != ScaleWeight && s.Factor != 0 {
		add("%s does not take factor", s.Type)
	}
	if s.Type != ForceTarget && s.Exclusive {
		add("%s does not take exclusive", s.Type)
	}
	if s.Type != PauseStage && s.Stage != "" {
		add("%s does not take stage", s.Type)
	}
	if s.FailMode != "" && s.FailMode != FailClosed && s.FailMode != FailOpen {
		add("unknown fail_mode %q", s.FailMode)
	}
	if s.ExpiresAt != nil && s.ExpiresAt.Sub(s.CreatedAt) > MaxTTL {
		add("ttl exceeds %s", MaxTTL)
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Check reports references the snapshot does not know.
func (s *Switch) Check(snap *config.Snapshot) error {
	var errs []string
	var scene *config.CScene
	if s.Scene != "" {
		if scene = snap.Scenes[s.Scene]; scene == nil {
			errs = append(errs, fmt.Sprintf("unknown scene %q", s.Scene))
		}
	}
	if s.Target != "" && snap.Targets[s.Target] == nil {
		errs = append(errs, fmt.Sprintf("unknown target %q", s.Target))
	}
	if s.Provider != "" && snap.Providers[s.Provider] == nil {
		errs = append(errs, fmt.Sprintf("unknown provider %q", s.Provider))
	} else if s.Key != "" && !slices.Contains(snap.Providers[s.Provider].KeyAliases(), s.Key) {
		errs = append(errs, fmt.Sprintf("provider %q has no key %q", s.Provider, s.Key))
	}
	if s.Stage != "" && scene != nil && !sceneHasStage(scene, s.Stage) {
		errs = append(errs, fmt.Sprintf("scene %q has no stage %q", s.Scene, s.Stage))
	}
	if s.Model != "" {
		found := false
		for _, t := range snap.Targets {
			if s.matchesModel(t) {
				found = true
				break
			}
		}
		if !found {
			errs = append(errs, fmt.Sprintf("no target serves a model matching %q", s.Model))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func sceneHasStage(sc *config.CScene, name string) bool {
	chains := [][]*config.CStage{sc.Chain}
	for _, r := range sc.Rules {
		chains = append(chains, r.Chain)
	}
	for _, v := range sc.Variants {
		chains = append(chains, v.Chain)
	}
	for _, c := range chains {
		for _, st := range c {
			if st.Spec.Name == name {
				return true
			}
		}
	}
	return false
}

func (s *Switch) matchesModel(t *config.CTarget) bool {
	if s.Provider != "" && t.Provider.Name != s.Provider {
		return false
	}
	ok, _ := path.Match(s.Model, t.Spec.Model)
	return ok
}

func (s *Switch) inScene(scene string) bool { return s.Scene == "" || s.Scene == scene }

func (s *Switch) live(now time.Time) bool { return s.ExpiresAt == nil || now.Before(*s.ExpiresAt) }

// View is the set of switches in force at one moment. It implements
// planner.Switches. The zero value has no switches.
type View struct {
	list  []Switch
	stale bool
}

// NewView builds a view. When stale, fail-open switches are dropped.
func NewView(list []Switch, stale bool) *View {
	return &View{list: list, stale: stale}
}

func (v *View) each(now time.Time, f func(s *Switch) bool) {
	if v == nil {
		return
	}
	for i := range v.list {
		s := &v.list[i]
		if !s.live(now) || (v.stale && s.Mode() == FailOpen) {
			continue
		}
		if f(s) {
			return
		}
	}
}

// Disabled returns the id of a switch removing t from scene.
func (v *View) Disabled(scene string, t *config.CTarget, now time.Time) (id string) {
	v.each(now, func(s *Switch) bool {
		if !s.inScene(scene) {
			return false
		}
		hit := false
		switch s.Type {
		case DisableTarget:
			hit = s.Target == t.Name
		case DisableProvider:
			hit = s.Provider == t.Provider.Name
		case DisableModel:
			hit = s.matchesModel(t)
		}
		if hit {
			id = s.ID
		}
		return hit
	})
	return id
}

// KeyDisabled returns the id of a switch disabling provider's key.
func (v *View) KeyDisabled(provider, key string, now time.Time) (id string) {
	v.each(now, func(s *Switch) bool {
		if s.Type == DisableKey && s.Provider == provider && s.Key == key {
			id = s.ID
			return true
		}
		return false
	})
	return id
}

// Paused returns the id of a switch pausing scene's stage.
func (v *View) Paused(scene, stage string, now time.Time) (id string) {
	v.each(now, func(s *Switch) bool {
		if s.Type == PauseStage && s.Scene == scene && s.Stage == stage {
			id = s.ID
			return true
		}
		return false
	})
	return id
}

// Forced returns the target a switch forces scene onto. The newest switch
// wins when several apply.
func (v *View) Forced(scene string, now time.Time) (target string, exclusive bool, id string) {
	var best *Switch
	v.each(now, func(s *Switch) bool {
		if s.Type == ForceTarget && s.Scene == scene && (best == nil || s.CreatedAt.After(best.CreatedAt)) {
			best = s
		}
		return false
	})
	if best == nil {
		return "", false, ""
	}
	return best.Target, best.Exclusive, best.ID
}

// Scale returns the weight factor for t in scene and the switch ids applied.
func (v *View) Scale(scene string, t *config.CTarget, now time.Time) (factor float64, ids []string) {
	factor = 1
	v.each(now, func(s *Switch) bool {
		if s.Type == ScaleWeight && s.Target == t.Name && s.inScene(scene) {
			factor *= s.Factor
			ids = append(ids, s.ID)
		}
		return false
	})
	return factor, ids
}

// Len is the number of switches in force at now.
func (v *View) Len(now time.Time) int {
	n := 0
	v.each(now, func(*Switch) bool { n++; return false })
	return n
}

// Key is where switch id is stored.
func Key(prefix, id string) string { return prefix + SwitchesPrefix + id }

// Decode parses a stored switch.
func Decode(data []byte) (Switch, error) {
	var s Switch
	if err := json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	return s, s.Validate()
}

// Put stores s. Switches with an expiry are written with a lease so the
// store removes them on time even if nobody is watching.
func Put(ctx context.Context, store kv.Store, prefix string, s Switch, now time.Time) error {
	if err := s.Validate(); err != nil {
		return err
	}
	data, _ := json.Marshal(s)
	if s.ExpiresAt == nil {
		return store.Put(ctx, Key(prefix, s.ID), data)
	}
	ttl := s.ExpiresAt.Sub(now)
	if ttl <= 0 {
		return errors.New("switch already expired")
	}
	return store.PutTTL(ctx, Key(prefix, s.ID), data, ttl)
}

// List returns every live switch, oldest first.
func List(ctx context.Context, store kv.Store, prefix string, now time.Time) ([]Switch, error) {
	all, err := store.List(ctx, prefix+SwitchesPrefix)
	if err != nil {
		return nil, err
	}
	return decodeAll(all, now), nil
}

func decodeAll(all map[string][]byte, now time.Time) []Switch {
	var out []Switch
	for _, data := range all {
		s, err := Decode(data)
		if err != nil || !s.live(now) {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Get returns one switch.
func Get(ctx context.Context, store kv.Store, prefix, id string) (Switch, bool, error) {
	data, ok, err := store.Get(ctx, Key(prefix, id))
	if err != nil || !ok {
		return Switch{}, false, err
	}
	s, err := Decode(data)
	return s, err == nil, err
}

// Delete removes a switch.
func Delete(ctx context.Context, store kv.Store, prefix, id string) (bool, error) {
	return store.Delete(ctx, Key(prefix, id))
}
