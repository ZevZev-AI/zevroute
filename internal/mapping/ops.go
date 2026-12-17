package mapping

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// NativePrefix makes a path read from the request's native parameters
// ($.zr_native.media_resolution) instead of the upstream body.
const NativePrefix = "zr_native"

// InputPrefix makes a path read from the neutral request view
// ($.zr_input.prompt) that the generic_json family builds bodies from.
const InputPrefix = "zr_input"

// OpSpec is one mapping operation as written in a release.
type OpSpec struct {
	Op    string                     `json:"op"`
	Path  string                     `json:"path,omitempty"`
	From  string                     `json:"from,omitempty"`
	To    string                     `json:"to,omitempty"`
	Value json.RawMessage            `json:"value,omitempty"`
	Map   map[string]json.RawMessage `json:"map,omitempty"`
	When  string                     `json:"when,omitempty"`
}

// Op is a compiled operation.
type Op struct {
	kind   string
	path   Path // target
	from   Path
	native bool // from reads a native parameter
	input  bool // from reads the neutral request view
	value  any
	vmap   map[string]any
	when   *Condition
}

// Ops are applied in order.
type Ops []Op

func decodeValue(raw json.RawMessage) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// CompileOps validates and compiles operations.
func CompileOps(specs []OpSpec) (Ops, error) {
	out := make(Ops, 0, len(specs))
	for i, s := range specs {
		op, err := compileOp(s)
		if err != nil {
			return nil, fmt.Errorf("request[%d] (%s): %w", i, s.Op, err)
		}
		out = append(out, op)
	}
	return out, nil
}

func compileOp(s OpSpec) (Op, error) {
	op := Op{kind: s.Op}
	var err error
	need := func(field, v string) (Path, error) {
		if v == "" {
			return nil, fmt.Errorf("%s is required", field)
		}
		p, err := ParsePath(v, false)
		if err != nil {
			return nil, err
		}
		if p[0].Key == NativePrefix || p[0].Key == InputPrefix {
			return nil, fmt.Errorf("%s cannot write to $.%s", field, p[0].Key)
		}
		return p, nil
	}
	switch s.Op {
	case "set", "default":
		if op.path, err = need("path", s.Path); err != nil {
			return op, err
		}
		if len(s.Value) == 0 {
			return op, fmt.Errorf("value is required")
		}
		if op.value, err = decodeValue(s.Value); err != nil {
			return op, fmt.Errorf("value: %w", err)
		}
	case "delete":
		if op.path, err = need("path", s.Path); err != nil {
			return op, err
		}
	case "map":
		if op.path, err = need("path", s.Path); err != nil {
			return op, err
		}
		if len(s.Map) == 0 {
			return op, fmt.Errorf("map is required")
		}
	case "move", "rename", "copy":
		if s.From == "" {
			return op, fmt.Errorf("from is required")
		}
		if op.from, err = ParsePath(s.From, false); err != nil {
			return op, err
		}
		if op.from[0].Key == NativePrefix {
			if len(op.from) != 2 {
				return op, fmt.Errorf("from %q: native parameters are flat ($.%s.<name>)", s.From, NativePrefix)
			}
			op.native = true
		}
		if op.from[0].Key == InputPrefix {
			if len(op.from) < 2 {
				return op, fmt.Errorf("from %q: name a field of $.%s", s.From, InputPrefix)
			}
			op.input, op.from = true, op.from[1:]
		}
		if op.path, err = need("to", s.To); err != nil {
			return op, err
		}
	default:
		return op, fmt.Errorf("unknown op %q (set, default, delete, map, move, rename, copy)", s.Op)
	}
	if len(s.Map) > 0 {
		if s.Op != "map" && s.Op != "move" && s.Op != "rename" && s.Op != "copy" {
			return op, fmt.Errorf("map only applies to map, move, rename and copy")
		}
		op.vmap = map[string]any{}
		for k, raw := range s.Map {
			if op.vmap[k], err = decodeValue(raw); err != nil {
				return op, fmt.Errorf("map[%s]: %w", k, err)
			}
		}
	}
	if s.When != "" {
		if op.when, err = CompileRequest(s.When); err != nil {
			return op, err
		}
	}
	return op, nil
}

// Input carries what the operations may read besides the body.
type Input struct {
	Vars   RequestVars
	Native map[string]json.RawMessage // allowed native parameters only
	// Request is the neutral request view ($.zr_input), when the family
	// provides one.
	Request any
}

// ReadsInput reports whether any operation reads $.zr_input.
func (ops Ops) ReadsInput() bool {
	for _, op := range ops {
		if op.input {
			return true
		}
	}
	return false
}

func scalarKey(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case bool:
		if x {
			return "true", true
		}
		return "false", true
	}
	return "", false
}

func (op Op) mapped(v any) any {
	if op.vmap == nil {
		return v
	}
	if k, ok := scalarKey(v); ok {
		if m, ok := op.vmap[k]; ok {
			return m
		}
	}
	return v
}

// Apply runs the operations on body in order.
func (ops Ops) Apply(body map[string]any, in Input) error {
	for _, op := range ops {
		if op.when != nil {
			ok, err := op.when.EvalRequest(in.Vars)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
		}
		switch op.kind {
		case "set":
			if err := op.path.Set(body, clone(op.value)); err != nil {
				return err
			}
		case "default":
			if _, ok := op.path.Get(body); !ok {
				if err := op.path.Set(body, clone(op.value)); err != nil {
					return err
				}
			}
		case "delete":
			op.path.Delete(body)
		case "map":
			if v, ok := op.path.Get(body); ok {
				if err := op.path.Set(body, op.mapped(v)); err != nil {
					return err
				}
			}
		case "move", "rename", "copy":
			var v any
			var ok bool
			if op.native {
				raw, has := in.Native[op.from[1].Key]
				if has {
					var err error
					if v, err = decodeValue(raw); err != nil {
						return err
					}
					ok = true
				}
			} else if op.input {
				if in.Request == nil {
					continue
				}
				if v, ok = op.from.Get(in.Request); ok {
					v = clone(v)
				}
			} else {
				v, ok = op.from.Get(body)
			}
			if !ok {
				continue
			}
			if err := op.path.Set(body, op.mapped(v)); err != nil {
				return err
			}
			if op.kind != "copy" && !op.native && !op.input {
				op.from.Delete(body)
			}
		}
	}
	return nil
}

// clone deep-copies a decoded JSON value so later edits cannot alias the
// compiled constant.
func clone(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = clone(e)
		}
		return m
	case []any:
		a := make([]any, len(x))
		for i, e := range x {
			a[i] = clone(e)
		}
		return a
	}
	return v
}

// DecodeObject decodes a JSON object preserving number precision.
func DecodeObject(data []byte) (map[string]any, error) {
	v, err := decodeValue(data)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("not a JSON object")
	}
	return m, nil
}

// Template replaces {name} with vars[name]. Unknown names are an error, so
// a typo cannot silently produce a wrong URL.
func Template(tmpl string, vars map[string]string) (string, error) {
	var b strings.Builder
	rest := tmpl
	for {
		i := strings.IndexByte(rest, '{')
		if i < 0 {
			b.WriteString(rest)
			return b.String(), nil
		}
		j := strings.IndexByte(rest[i:], '}')
		if j < 0 {
			return "", fmt.Errorf("template %q: unclosed {", tmpl)
		}
		name := rest[i+1 : i+j]
		v, ok := vars[name]
		if !ok {
			return "", fmt.Errorf("template %q: unknown variable {%s}", tmpl, name)
		}
		b.WriteString(rest[:i])
		b.WriteString(v)
		rest = rest[i+j+1:]
	}
}

// TemplateVars lists the {names} a template uses.
func TemplateVars(tmpl string) []string {
	var out []string
	rest := tmpl
	for {
		i := strings.IndexByte(rest, '{')
		if i < 0 {
			return out
		}
		j := strings.IndexByte(rest[i:], '}')
		if j < 0 {
			return out
		}
		out = append(out, rest[i+1:i+j])
		rest = rest[i+j+1:]
	}
}
