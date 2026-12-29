package release

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/catalog"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/probe"
)

// Draft is a release derived from the active one, ready to diff and publish.
type Draft struct {
	Base     string // active release id ("" when none)
	Old      []byte
	Document []byte
}

// Derive applies mutate to a copy of the active document.
func (m *Manager) Derive(ctx context.Context, mutate func(*config.Document) error) (Draft, error) {
	cur, _, err := m.Current(ctx)
	if err != nil {
		return Draft{}, err
	}
	var d Draft
	doc := config.Document{SchemaVersion: config.SchemaVersion}
	if cur.Release != "" {
		d.Base = cur.Release
		if d.Old, err = m.Document(ctx, cur.Release); err != nil {
			return Draft{}, err
		}
		if err := yaml.Unmarshal(d.Old, &doc); err != nil {
			return Draft{}, fmt.Errorf("active release: %w", err)
		}
	}
	if err := mutate(&doc); err != nil {
		return Draft{}, err
	}
	if d.Document, err = yaml.Marshal(doc); err != nil {
		return Draft{}, err
	}
	if _, err := config.Load(d.Document, "draft", 0, "draft"); err != nil {
		return Draft{}, err
	}
	return d, nil
}

var idUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// NewReleaseID names a generated release.
func NewReleaseID(now time.Time, action, subject string) string {
	id := "r-" + now.UTC().Format("20060102-150405") + "-" + action + "-" + idUnsafe.ReplaceAllString(subject, "-")
	if len(id) > 128 {
		id = id[:128]
	}
	return id
}

var providerName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

var targetUnsafe = regexp.MustCompile(`[^A-Za-z0-9_.@:-]+`)

// TargetName is the target onboarding creates for provider × model.
func TargetName(provider, model string) string {
	return provider + "-" + strings.Trim(targetUnsafe.ReplaceAllString(model, "-"), "-")
}

// ProviderSpec describes a channel to onboard.
type ProviderSpec struct {
	Name            string
	Dialect         string
	BaseURL         string
	DialectVars     map[string]string
	Credentials     []string // refs, e.g. secret://name-k1
	Models          []string // upstream model ids
	Tags            []string
	FaultDomain     string
	SubmitSemantics string
	Priority        int
	Weight          int
	Status          string // default testing
}

// AddProvider adds a provider and one target per model, with capabilities
// prefilled from the model library. It returns notes for the operator.
func AddProvider(doc *config.Document, s ProviderSpec) ([]string, error) {
	if !providerName.MatchString(s.Name) {
		return nil, fmt.Errorf("provider name %q: use lowercase letters, digits, - and _", s.Name)
	}
	if _, exists := doc.Providers[s.Name]; exists {
		return nil, fmt.Errorf("provider %s already exists", s.Name)
	}
	status := s.Status
	if status == "" {
		status = config.StatusTesting
	}
	p := config.Provider{
		Dialect: s.Dialect, BaseURL: s.BaseURL, DialectVars: s.DialectVars, FaultDomain: s.FaultDomain,
		SubmitSemantics: s.SubmitSemantics, Status: status, Tags: s.Tags, Priority: s.Priority, Weight: s.Weight,
	}
	for i, ref := range s.Credentials {
		p.Credentials = append(p.Credentials, config.CredentialRef{Ref: ref, Alias: fmt.Sprintf("k%d", i+1)})
	}
	if doc.Providers == nil {
		doc.Providers = map[string]config.Provider{}
	}
	if doc.Targets == nil {
		doc.Targets = map[string]config.Target{}
	}
	doc.Providers[s.Name] = p
	notes, err := addTargets(doc, s.Name, s.Models)
	if err != nil {
		return nil, err
	}
	if len(s.Models) == 0 {
		notes = append(notes, fmt.Sprintf("%s has no targets yet: list the upstream models with zrctl provider models %s", s.Name, s.Name))
	}
	return notes, nil
}

// addTargets adds one target per model with capabilities prefilled from
// the model library.
func addTargets(doc *config.Document, provider string, models []string) ([]string, error) {
	if doc.Targets == nil {
		doc.Targets = map[string]config.Target{}
	}
	var notes []string
	for _, model := range models {
		name := TargetName(provider, model)
		if _, exists := doc.Targets[name]; exists {
			return nil, fmt.Errorf("target %s already exists", name)
		}
		t := config.Target{Provider: provider, Model: model, Capabilities: config.Capabilities{Modalities: []string{"text"}}}
		if m, ok := catalog.LookupModel(model); ok {
			t.Capabilities = config.Capabilities{Modalities: m.Modalities, JSON: m.JSON, Tools: m.Tools, Embedding: m.Embedding}
			notes = append(notes, fmt.Sprintf("%s: capabilities from library entry %s", name, m.Name))
		} else {
			notes = append(notes, fmt.Sprintf("%s: unknown model, declared text only (edit after probing)", name))
		}
		doc.Targets[name] = t
	}
	return notes, nil
}

// ProviderTargets lists the provider's target names, sorted.
func ProviderTargets(doc *config.Document, provider string) []string {
	var out []string
	for name, t := range doc.Targets {
		if t.Provider == provider {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// SetProviderStatus changes a provider's lifecycle status.
func SetProviderStatus(doc *config.Document, provider, status string) error {
	p, ok := doc.Providers[provider]
	if !ok {
		return fmt.Errorf("provider %s not found", provider)
	}
	valid := false
	for _, s := range config.Statuses {
		valid = valid || s == status
	}
	if !valid {
		return fmt.Errorf("status must be one of %v", config.Statuses)
	}
	p.Status = status
	doc.Providers[provider] = p
	return nil
}

// ApplyProbe removes capabilities the probe showed do not work and returns
// what changed. Targets without a report are left alone.
func ApplyProbe(doc *config.Document, provider string, reports map[string]probe.Report) []string {
	var notes []string
	for _, name := range ProviderTargets(doc, provider) {
		r, ok := reports[name]
		if !ok {
			continue
		}
		t := doc.Targets[name]
		for _, it := range r.Failed() {
			switch {
			case it == probe.JSON && t.Capabilities.JSON:
				t.Capabilities.JSON = false
				notes = append(notes, name+": json removed (probe failed)")
			case it == probe.Tools && t.Capabilities.Tools:
				t.Capabilities.Tools = false
				notes = append(notes, name+": tools removed (probe failed)")
			case it == probe.Stream && !t.Capabilities.NoStream:
				t.Capabilities.NoStream = true
				notes = append(notes, name+": streaming disabled (probe failed)")
			case probe.Modality(it) != "" && slices.Contains(t.Capabilities.Modalities, probe.Modality(it)):
				m := probe.Modality(it)
				t.Capabilities.Modalities = slices.DeleteFunc(slices.Clone(t.Capabilities.Modalities), func(x string) bool { return x == m })
				notes = append(notes, name+": "+m+" input removed (probe failed)")
			}
		}
		for _, x := range r.Results {
			if x.Item != probe.Native || len(x.FailedKeys) == 0 || t.Native == nil {
				continue
			}
			native := maps.Clone(t.Native)
			for _, k := range x.FailedKeys {
				if _, ok := native[k]; ok {
					delete(native, k)
					notes = append(notes, name+": native "+k+" removed (probe failed)")
				}
			}
			t.Native = native
		}
		doc.Targets[name] = t
	}
	return notes
}

// References lists where scenes and chains name any of targets explicitly.
func References(doc *config.Document, targets []string) []string {
	want := map[string]bool{}
	for _, t := range targets {
		want[t] = true
	}
	var out []string
	check := func(where string, stages []config.Stage) {
		for _, st := range stages {
			for _, c := range st.Candidates {
				if want[c.Target] {
					out = append(out, fmt.Sprintf("%s stage %s: candidate %s", where, st.Name, c.Target))
				}
				if want[c.Spillover] {
					out = append(out, fmt.Sprintf("%s stage %s: spillover %s", where, st.Name, c.Spillover))
				}
			}
			if want[st.Default] {
				out = append(out, fmt.Sprintf("%s stage %s: default %s", where, st.Name, st.Default))
			}
			for name := range st.Weights {
				if want[name] {
					out = append(out, fmt.Sprintf("%s stage %s: weights %s", where, st.Name, name))
				}
			}
		}
	}
	for name, c := range doc.Chains {
		check("chain "+name, c)
	}
	for name, sc := range doc.Scenes {
		check("scene "+name, sc.Chain)
	}
	sort.Strings(out)
	return out
}

// RemoveProvider deletes a provider and its targets unless scenes name the
// targets explicitly. It returns the secret ids the provider used.
func RemoveProvider(doc *config.Document, provider string) ([]string, error) {
	p, ok := doc.Providers[provider]
	if !ok {
		return nil, fmt.Errorf("provider %s not found", provider)
	}
	targets := ProviderTargets(doc, provider)
	if refs := References(doc, targets); len(refs) > 0 {
		return nil, fmt.Errorf("still referenced (disable it instead, or edit these first):\n  %s", strings.Join(refs, "\n  "))
	}
	var secretIDs []string
	for _, c := range p.Credentials {
		if id, ok := strings.CutPrefix(c.Ref, "secret://"); ok {
			secretIDs = append(secretIDs, id)
		}
	}
	for _, t := range targets {
		delete(doc.Targets, t)
	}
	delete(doc.Providers, provider)
	return secretIDs, nil
}

// PromoteNote marks a forced promotion in the release note, so the audit log
// shows that the probe gate was overridden.
func PromoteNote(note string, force bool) string {
	if !force {
		return note
	}
	if note == "" {
		return "forced past probe gate"
	}
	return "forced past probe gate: " + note
}

// blockingProbe items prevent promotion; capability items are dropped.
var blockingProbe = map[probe.Item]bool{probe.Auth: true, probe.Chat: true, probe.Invalid: true}

// Promote moves a provider to status to. Unless force, every target needs a
// probe report without blocking failures; failed capabilities are removed.
func Promote(doc *config.Document, provider, to string, reports map[string]probe.Report, force bool) ([]string, error) {
	if to != config.StatusCanary && to != config.StatusEnabled && to != config.StatusShadow {
		return nil, errors.New("promote to shadow, canary or enabled")
	}
	if _, ok := doc.Providers[provider]; !ok {
		return nil, fmt.Errorf("provider %s not found", provider)
	}
	if !force {
		var problems []string
		for _, t := range ProviderTargets(doc, provider) {
			r, ok := reports[t]
			if !ok {
				problems = append(problems, t+": never probed")
				continue
			}
			for _, it := range r.Failed() {
				if blockingProbe[it] {
					problems = append(problems, fmt.Sprintf("%s: %s failed", t, it))
				}
			}
		}
		if len(problems) > 0 {
			return nil, fmt.Errorf("not promoting %s (probe it first, or force):\n  %s", provider, strings.Join(problems, "\n  "))
		}
	}
	notes := ApplyProbe(doc, provider, reports)
	return notes, SetProviderStatus(doc, provider, to)
}
