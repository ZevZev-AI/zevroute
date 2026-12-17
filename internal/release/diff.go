package release

import (
	"encoding/json"
	"fmt"
	"sort"

	"sigs.k8s.io/yaml"
)

// Change is one difference between two documents.
type Change struct {
	Path string `json:"path"`
	Kind string `json:"kind"` // added, removed, changed
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// Diff compares two configuration documents structurally (YAML or JSON).
// Lists whose items carry a name (stages, rules, variants) or target
// (candidates) are matched by that key, so reordering shows up as a change
// of order rather than as every item changing.
func Diff(a, b []byte) ([]Change, error) {
	va, err := decodeAny(a)
	if err != nil {
		return nil, fmt.Errorf("old document: %w", err)
	}
	vb, err := decodeAny(b)
	if err != nil {
		return nil, fmt.Errorf("new document: %w", err)
	}
	fa, fb := map[string]string{}, map[string]string{}
	flatten("", va, fa)
	flatten("", vb, fb)
	var out []Change
	for k, x := range fa {
		y, ok := fb[k]
		switch {
		case !ok:
			out = append(out, Change{Path: k, Kind: "removed", From: x})
		case x != y:
			out = append(out, Change{Path: k, Kind: "changed", From: x, To: y})
		}
	}
	for k, y := range fb {
		if _, ok := fa[k]; !ok {
			out = append(out, Change{Path: k, Kind: "added", To: y})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func decodeAny(doc []byte) (any, error) {
	if len(doc) == 0 {
		return map[string]any{}, nil
	}
	j, err := yaml.YAMLToJSON(doc)
	if err != nil {
		return nil, err
	}
	var v any
	return v, json.Unmarshal(j, &v)
}

func join(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func leaf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// listKey returns the field that identifies items of list, if every item has
// a distinct one.
func listKey(list []any) string {
	for _, field := range []string{"name", "target", "id"} {
		seen := map[string]bool{}
		ok := len(list) > 0
		for _, it := range list {
			m, isMap := it.(map[string]any)
			s, isStr := m[field].(string)
			if !isMap || !isStr || seen[s] {
				ok = false
				break
			}
			seen[s] = true
		}
		if ok {
			return field
		}
	}
	return ""
}

func flatten(prefix string, v any, out map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		// Empty objects are treated as absent: they carry no settings.
		for k, x := range t {
			flatten(join(prefix, k), x, out)
		}
	case []any:
		field := listKey(t)
		if field == "" {
			// Scalar lists and anonymous items compare as a whole.
			out[prefix] = leaf(t)
			return
		}
		order := make([]any, 0, len(t))
		for _, it := range t {
			m := it.(map[string]any)
			order = append(order, m[field])
			p := fmt.Sprintf("%s[%s=%s]", prefix, field, m[field])
			rest := make(map[string]any, len(m))
			for k, x := range m {
				if k != field {
					rest[k] = x
				}
			}
			flatten(p, rest, out)
		}
		out[prefix+"#order"] = leaf(order)
	default:
		out[prefix] = leaf(v)
	}
}
