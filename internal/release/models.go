package release

import (
	"fmt"
	"sort"

	"github.com/ZevZev-AI/zevroute/catalog"
	"github.com/ZevZev-AI/zevroute/internal/config"
)

// ModelCandidate is one upstream model of a provider, as discovery lists it.
type ModelCandidate struct {
	ID string `json:"id"`
	// Target is the release's existing target for the model, if any.
	Target string `json:"target,omitempty"`
	// Library is the matching capability library entry, if any.
	Library    string   `json:"library,omitempty"`
	Modalities []string `json:"modalities,omitempty"`
	JSON       bool     `json:"json,omitempty"`
	Tools      bool     `json:"tools,omitempty"`
	Embedding  bool     `json:"embedding,omitempty"`
}

// DescribeModels annotates upstream model ids of provider with the
// release's existing targets and the capability library.
func DescribeModels(doc *config.Document, provider string, ids []string) []ModelCandidate {
	existing := map[string]string{}
	for name, t := range doc.Targets {
		if t.Provider == provider {
			existing[t.Model] = name
		}
	}
	out := make([]ModelCandidate, 0, len(ids))
	for _, id := range ids {
		c := ModelCandidate{ID: id, Target: existing[id]}
		if m, ok := catalog.LookupModel(id); ok {
			c.Library, c.Modalities, c.JSON, c.Tools, c.Embedding = m.Name, m.Modalities, m.JSON, m.Tools, m.Embedding
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// AddModels adds targets for models to an existing provider. Models that
// already have a target of the provider are an error. Adding to a
// provider that takes traffic requires force: tag selectors may route to
// the new targets before they are probed.
func AddModels(doc *config.Document, provider string, models []string, force bool) ([]string, error) {
	p, ok := doc.Providers[provider]
	if !ok {
		return nil, fmt.Errorf("provider %s not found", provider)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("no models to add")
	}
	if st := p.Status; (st == "" || st == config.StatusEnabled || st == config.StatusCanary) && !force {
		return nil, fmt.Errorf("provider %s is %s: new targets may receive traffic before they are probed; set it to testing first or force", provider, orEnabled(st))
	}
	for name, t := range doc.Targets {
		for _, m := range models {
			if t.Provider == provider && t.Model == m {
				return nil, fmt.Errorf("model %s already has target %s", m, name)
			}
		}
	}
	return addTargets(doc, provider, models)
}

func orEnabled(s string) string {
	if s == "" {
		return config.StatusEnabled
	}
	return s
}
