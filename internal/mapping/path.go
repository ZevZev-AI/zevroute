// Package mapping is the data half of the dialect engine: a JSON path
// subset, ordered body mapping operations and sandboxed CEL conditions.
// It has no knowledge of protocols; internal/dialect applies it.
package mapping

import (
	"fmt"
	"strconv"
	"strings"
)

// Path is a parsed JSON path: $.a.b[0]["c-d"] and, for lists, [*].
type Path []Segment

// Segment is one step of a path.
type Segment struct {
	Key   string
	Index int // valid when IsIndex
	// IsIndex selects an array element; Wildcard selects all elements.
	IsIndex  bool
	Wildcard bool
}

func (p Path) String() string {
	var b strings.Builder
	b.WriteString("$")
	for _, s := range p {
		switch {
		case s.Wildcard:
			b.WriteString("[*]")
		case s.IsIndex:
			fmt.Fprintf(&b, "[%d]", s.Index)
		case isIdent(s.Key):
			b.WriteString("." + s.Key)
		default:
			fmt.Fprintf(&b, "[%q]", s.Key)
		}
	}
	return b.String()
}

func isIdent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// ParsePath parses "$.a.b[0]['k']". allowWildcard permits [*].
func ParsePath(s string, allowWildcard bool) (Path, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), "$")
	if !ok {
		return nil, fmt.Errorf("path %q must start with $", s)
	}
	var p Path
	for rest != "" {
		switch rest[0] {
		case '.':
			rest = rest[1:]
			i := strings.IndexAny(rest, ".[")
			if i < 0 {
				i = len(rest)
			}
			key := rest[:i]
			if !isIdent(key) {
				return nil, fmt.Errorf("path %q: bad key %q", s, key)
			}
			p = append(p, Segment{Key: key})
			rest = rest[i:]
		case '[':
			end := strings.IndexByte(rest, ']')
			if end < 0 {
				return nil, fmt.Errorf("path %q: unclosed [", s)
			}
			inner := rest[1:end]
			rest = rest[end+1:]
			switch {
			case inner == "*":
				if !allowWildcard {
					return nil, fmt.Errorf("path %q: [*] is not allowed here", s)
				}
				p = append(p, Segment{Wildcard: true})
			case len(inner) >= 2 && (inner[0] == '"' || inner[0] == '\'') && inner[len(inner)-1] == inner[0]:
				p = append(p, Segment{Key: inner[1 : len(inner)-1]})
			default:
				n, err := strconv.Atoi(inner)
				if err != nil || n < 0 {
					return nil, fmt.Errorf("path %q: bad index %q", s, inner)
				}
				p = append(p, Segment{Index: n, IsIndex: true})
			}
		default:
			return nil, fmt.Errorf("path %q: unexpected %q", s, rest[0])
		}
	}
	if len(p) == 0 {
		return nil, fmt.Errorf("path %q selects the whole document", s)
	}
	return p, nil
}

// Get returns the value at p.
func (p Path) Get(doc any) (any, bool) {
	cur := doc
	for _, s := range p {
		switch {
		case s.IsIndex:
			a, ok := cur.([]any)
			if !ok || s.Index >= len(a) {
				return nil, false
			}
			cur = a[s.Index]
		default:
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			v, ok := m[s.Key]
			if !ok {
				return nil, false
			}
			cur = v
		}
	}
	return cur, true
}

// All returns every value matched by a path that may contain [*].
func (p Path) All(doc any) []any {
	cur := []any{doc}
	for _, s := range p {
		var next []any
		for _, v := range cur {
			switch {
			case s.Wildcard:
				if a, ok := v.([]any); ok {
					next = append(next, a...)
				}
			case s.IsIndex:
				if a, ok := v.([]any); ok && s.Index < len(a) {
					next = append(next, a[s.Index])
				}
			default:
				if m, ok := v.(map[string]any); ok {
					if x, ok := m[s.Key]; ok {
						next = append(next, x)
					}
				}
			}
		}
		cur = next
	}
	return cur
}

// Set writes v at p, creating intermediate objects. It fails when an
// existing value on the way has the wrong shape or an index is missing.
func (p Path) Set(doc map[string]any, v any) error {
	var cur any = doc
	for i, s := range p {
		last := i == len(p)-1
		switch {
		case s.IsIndex:
			a, ok := cur.([]any)
			if !ok || s.Index >= len(a) {
				return fmt.Errorf("%s: no element %d", p, s.Index)
			}
			if last {
				a[s.Index] = v
				return nil
			}
			cur = a[s.Index]
		default:
			m, ok := cur.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: %q is not inside an object", p, s.Key)
			}
			if last {
				m[s.Key] = v
				return nil
			}
			next, ok := m[s.Key]
			if !ok || next == nil {
				if p[i+1].IsIndex {
					return fmt.Errorf("%s: no array at %q", p, s.Key)
				}
				next = map[string]any{}
				m[s.Key] = next
			}
			cur = next
		}
	}
	return nil
}

// Delete removes the value at p; a missing value is not an error.
func (p Path) Delete(doc map[string]any) {
	parent, ok := p[:len(p)-1].Get(doc)
	if len(p) == 1 {
		parent, ok = doc, true
	}
	if !ok {
		return
	}
	last := p[len(p)-1]
	switch c := parent.(type) {
	case map[string]any:
		if !last.IsIndex {
			delete(c, last.Key)
		}
	case []any:
		// Deleting from arrays would shift indexes; set null instead.
		if last.IsIndex && last.Index < len(c) {
			c[last.Index] = nil
		}
	}
}
