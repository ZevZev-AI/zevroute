// Package catalog embeds the built-in data shipped with ZevRoute: dialects
// (catalog/dialects/*.yaml, one dialect per file, named after the file) and
// the model capability library (catalog/models/*.yaml) used to prefill
// targets during onboarding. A release may define its own dialects or
// override these by name.
package catalog

import (
	"embed"
	"io/fs"
	"path"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

//go:embed dialects/*.yaml
var dialects embed.FS

//go:embed models/*.yaml
var models embed.FS

// Model is one entry of the capability library.
type Model struct {
	Name       string   `json:"name"`
	Match      []string `json:"match"`
	Modalities []string `json:"modalities"`
	JSON       bool     `json:"json,omitempty"`
	Tools      bool     `json:"tools,omitempty"`
	Context    int      `json:"context,omitempty"`
	// Embedding marks an embedding model.
	Embedding bool `json:"embedding,omitempty"`
}

// Models returns the capability library.
func Models() []Model {
	var out []Model
	entries, _ := fs.ReadDir(models, "models")
	for _, e := range entries {
		data, err := models.ReadFile(path.Join("models", e.Name()))
		if err != nil {
			continue
		}
		var f struct {
			Models []Model `json:"models"`
		}
		if yaml.Unmarshal(data, &f) == nil {
			out = append(out, f.Models...)
		}
	}
	return out
}

// LookupModel finds the library entry for an upstream model id. Unknown
// models report ok=false; callers should then assume text only.
func LookupModel(id string) (Model, bool) {
	id = strings.ToLower(id)
	// Prefer the longest matching pattern (gpt-4o-mini over gpt-4o*).
	var best Model
	bestLen := -1
	for _, m := range Models() {
		for _, g := range m.Match {
			if ok, _ := path.Match(g, id); ok && len(g) > bestLen {
				best, bestLen = m, len(g)
			}
		}
	}
	return best, bestLen >= 0
}

// Dialects returns the built-in dialect documents by name.
func Dialects() map[string][]byte {
	out := map[string][]byte{}
	entries, _ := fs.ReadDir(dialects, "dialects")
	for _, e := range entries {
		data, err := dialects.ReadFile(path.Join("dialects", e.Name()))
		if err != nil {
			continue
		}
		out[strings.TrimSuffix(e.Name(), ".yaml")] = data
	}
	return out
}

// DialectNames lists the built-in dialects.
func DialectNames() []string {
	var names []string
	for n := range Dialects() {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
