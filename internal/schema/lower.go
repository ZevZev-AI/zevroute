package schema

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

// Lowering operations (dialect schema_lowering.ops). They rewrite only the
// copy sent upstream; output is always checked against the caller's schema.
const (
	// LowerDropUniqueItems removes uniqueItems.
	LowerDropUniqueItems = "drop_unique_items"
	// LowerNullableUnion turns type [T, "null"] into type T + nullable,
	// and anyOf/oneOf [S, {type: null}] into S + nullable.
	LowerNullableUnion = "nullable_union"
	// LowerStripNullEnum removes null from enum and marks the schema nullable.
	LowerStripNullEnum = "strip_null_enum"
	// LowerNumericEnumToRange replaces an all-number enum with
	// minimum/maximum (lossy; the original schema still validates).
	LowerNumericEnumToRange = "numeric_enum_to_range"
)

// LowerOps lists the lowering operations.
var LowerOps = []string{LowerDropUniqueItems, LowerNullableUnion, LowerStripNullEnum, LowerNumericEnumToRange}

// Lowering is a compiled schema_lowering.
type Lowering struct {
	ops  map[string]bool
	drop map[string]bool
}

// NewLowering validates ops and the keywords to drop.
func NewLowering(ops, drop []string) (*Lowering, error) {
	l := &Lowering{ops: map[string]bool{}, drop: map[string]bool{}}
	for _, op := range ops {
		known := false
		for _, k := range LowerOps {
			known = known || k == op
		}
		if !known {
			return nil, fmt.Errorf("unknown op %q (want one of %v)", op, LowerOps)
		}
		l.ops[op] = true
	}
	for _, k := range drop {
		if k == "" || k == "type" || k == "properties" || k == "items" {
			return nil, fmt.Errorf("drop_keywords cannot remove %q", k)
		}
		l.drop[k] = true
	}
	return l, nil
}

// Empty reports whether l changes nothing.
func (l *Lowering) Empty() bool { return l == nil || len(l.ops) == 0 && len(l.drop) == 0 }

// Lower returns the rewritten schema; raw is not modified.
func (l *Lowering) Lower(raw json.RawMessage) (json.RawMessage, error) {
	if l.Empty() {
		return raw, nil
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	l.walk(doc)
	return json.Marshal(doc)
}

// Schema-valued keywords; the walkers recurse only through these so that
// property names and enum values are never mistaken for keywords.
var (
	subSchema  = []string{"items", "additionalProperties", "not", "if", "then", "else", "contains", "propertyNames", "unevaluatedItems", "unevaluatedProperties", "additionalItems"}
	subList    = []string{"allOf", "anyOf", "oneOf", "prefixItems", "items"}
	subByNames = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}
)

func children(m map[string]any, visit func(any)) {
	for _, k := range subSchema {
		if v, ok := m[k].(map[string]any); ok {
			visit(v)
		}
	}
	for _, k := range subList {
		if vs, ok := m[k].([]any); ok {
			for _, v := range vs {
				visit(v)
			}
		}
	}
	for _, k := range subByNames {
		if vs, ok := m[k].(map[string]any); ok {
			for _, v := range vs {
				visit(v)
			}
		}
	}
}

func (l *Lowering) walk(node any) {
	m, ok := node.(map[string]any)
	if !ok {
		return
	}
	children(m, l.walk)
	for k := range l.drop {
		delete(m, k)
	}
	if l.ops[LowerDropUniqueItems] {
		delete(m, "uniqueItems")
	}
	if l.ops[LowerNullableUnion] {
		nullableUnion(m)
	}
	if l.ops[LowerStripNullEnum] {
		if vs, ok := m["enum"].([]any); ok {
			kept := vs[:0:0]
			for _, v := range vs {
				if v != nil {
					kept = append(kept, v)
				}
			}
			if len(kept) < len(vs) && len(kept) > 0 {
				m["enum"] = kept
				m["nullable"] = true
			}
		}
	}
	if l.ops[LowerNumericEnumToRange] {
		numericRange(m)
	}
}

func nullableUnion(m map[string]any) {
	if ts, ok := m["type"].([]any); ok {
		var rest []any
		null := false
		for _, t := range ts {
			if t == "null" {
				null = true
			} else {
				rest = append(rest, t)
			}
		}
		if null && len(rest) == 1 {
			m["type"] = rest[0]
			m["nullable"] = true
		}
	}
	for _, k := range []string{"anyOf", "oneOf"} {
		vs, ok := m[k].([]any)
		if !ok || len(vs) != 2 {
			continue
		}
		for i, v := range vs {
			s, ok := v.(map[string]any)
			if !ok || len(s) != 1 || s["type"] != "null" {
				continue
			}
			other, ok := vs[1-i].(map[string]any)
			if !ok {
				break
			}
			delete(m, k)
			for ok2, ov := range other {
				if _, exists := m[ok2]; !exists {
					m[ok2] = ov
				}
			}
			m["nullable"] = true
			break
		}
	}
}

func numericRange(m map[string]any) {
	vs, ok := m["enum"].([]any)
	if !ok || len(vs) == 0 {
		return
	}
	nums := make([]float64, 0, len(vs))
	for _, v := range vs {
		f, ok := v.(float64)
		if !ok {
			return
		}
		nums = append(nums, f)
	}
	sort.Float64s(nums)
	delete(m, "enum")
	m["minimum"], m["maximum"] = nums[0], nums[len(nums)-1]
	if _, ok := m["type"]; !ok {
		integral := true
		for _, f := range nums {
			integral = integral && f == math.Trunc(f)
		}
		if integral {
			m["type"] = "integer"
		} else {
			m["type"] = "number"
		}
	}
}

// HasKeyword reports whether any (sub)schema of raw uses keyword.
func HasKeyword(raw json.RawMessage, keyword string) bool {
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	found := false
	var visit func(any)
	visit = func(node any) {
		m, ok := node.(map[string]any)
		if !ok || found {
			return
		}
		if _, ok := m[keyword]; ok {
			found = true
			return
		}
		children(m, visit)
	}
	visit(doc)
	return found
}
