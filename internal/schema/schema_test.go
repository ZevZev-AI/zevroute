package schema

import (
	"encoding/json"
	"strings"
	"testing"
)

const person = `{"type":"object","required":["name","age"],"properties":{
  "name":{"type":"string"},"age":{"type":"integer","minimum":0},
  "tags":{"type":"array","items":{"type":"string"},"uniqueItems":true}},
  "additionalProperties":false}`

func TestCheck(t *testing.T) {
	s, err := Compile(json.RawMessage(person))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		text, result, keyword, path string
		missing                     []string
	}{
		{`{"name":"a","age":3}`, OK, "", "", nil},
		{"```json\n{\"name\":\"a\",\"age\":3}\n```", OK, "", "", nil},
		{`{"name":"a"}`, Mismatch, "required", "/", []string{"age"}},
		{`{"name":"a","age":"secret-value"}`, Mismatch, "type", "/properties/age", nil},
		{`{"name":"a","age":1,"tags":["x","x"]}`, Mismatch, "uniqueItems", "/properties/tags", nil},
		{`{"name":"a","age":1,"extra":"secret-value"}`, Mismatch, "additionalProperties", "/", nil},
		{`not json`, NotJSON, "", "", nil},
	}
	for _, c := range cases {
		r := s.Check(c.text, 0)
		if r.Result != c.result {
			t.Fatalf("%s: result %s, want %s (%+v)", c.text, r.Result, c.result, r)
		}
		if c.keyword == "" {
			continue
		}
		if len(r.Errors) != 1 || r.Errors[0].Keyword != c.keyword || r.Errors[0].Path != c.path {
			t.Fatalf("%s: errors %+v, want %s at %s", c.text, r.Errors, c.keyword, c.path)
		}
		if strings.Join(r.Errors[0].Missing, ",") != strings.Join(c.missing, ",") {
			t.Fatalf("%s: missing %v", c.text, r.Errors[0].Missing)
		}
		if b, _ := json.Marshal(r); strings.Contains(string(b), "secret") {
			t.Fatalf("report leaks output: %s", b)
		}
	}
}

func TestCheckMaxErrors(t *testing.T) {
	s, err := Compile(json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"},"c":{"type":"string"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r := s.Check(`{"a":1,"b":2,"c":3}`, 2); r.Result != Mismatch || len(r.Errors) != 2 {
		t.Fatalf("%+v", r)
	}
}

func TestCompileRefusesExternalRefs(t *testing.T) {
	if _, err := Compile(json.RawMessage(`{"$ref":"https://example.com/s.json"}`)); err == nil {
		t.Fatal("external $ref compiled")
	}
	if _, err := Compile(json.RawMessage(`{"$defs":{"n":{"type":"integer"}},"properties":{"x":{"$ref":"#/$defs/n"}}}`)); err != nil {
		t.Fatalf("local $ref: %v", err)
	}
}

func TestCache(t *testing.T) {
	c := NewCache(2)
	a, _ := c.Get(json.RawMessage(`{"type":"string"}`))
	b, _ := c.Get(json.RawMessage(`{"type":"string"}`))
	if a == nil || a != b {
		t.Fatal("cache miss on the same schema")
	}
	if _, err := c.Get(json.RawMessage(`{"type":`)); err == nil {
		t.Fatal("bad schema compiled")
	}
	c.Get(json.RawMessage(`{"type":"integer"}`))
	if c.order.Len() != 2 {
		t.Fatalf("len %d", c.order.Len())
	}
}

func TestLower(t *testing.T) {
	l, err := NewLowering(LowerOps, []string{"format"})
	if err != nil {
		t.Fatal(err)
	}
	in := `{"type":"object","properties":{
	  "uniqueItems":{"type":["string","null"],"format":"email"},
	  "tags":{"type":"array","uniqueItems":true,"items":{"enum":["a",null]}},
	  "level":{"enum":[1,3,2]},
	  "ratio":{"type":"number","enum":[0.5,1.5]},
	  "maybe":{"anyOf":[{"type":"string","minLength":1},{"type":"null"}],"description":"d"},
	  "data":{"const":{"uniqueItems":true}}}}`
	out, err := l.Lower(json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	props := got["properties"].(map[string]any)
	if _, ok := props["uniqueItems"]; !ok {
		t.Fatal("a property named like a keyword was dropped")
	}
	u := props["uniqueItems"].(map[string]any)
	if u["type"] != "string" || u["nullable"] != true || u["format"] != nil {
		t.Fatalf("nullable_union / drop: %v", u)
	}
	tags := props["tags"].(map[string]any)
	if _, ok := tags["uniqueItems"]; ok {
		t.Fatalf("uniqueItems kept: %v", tags)
	}
	items := tags["items"].(map[string]any)
	if len(items["enum"].([]any)) != 1 || items["nullable"] != true {
		t.Fatalf("strip_null_enum: %v", items)
	}
	lv := props["level"].(map[string]any)
	if lv["minimum"] != 1.0 || lv["maximum"] != 3.0 || lv["type"] != "integer" || lv["enum"] != nil {
		t.Fatalf("numeric_enum_to_range: %v", lv)
	}
	if r := props["ratio"].(map[string]any); r["type"] != "number" || r["minimum"] != 0.5 {
		t.Fatalf("ratio: %v", r)
	}
	m := props["maybe"].(map[string]any)
	if m["type"] != "string" || m["nullable"] != true || m["minLength"] != 1.0 || m["anyOf"] != nil || m["description"] != "d" {
		t.Fatalf("anyOf null: %v", m)
	}
	if c := props["data"].(map[string]any)["const"].(map[string]any); c["uniqueItems"] != true {
		t.Fatalf("const value rewritten: %v", c)
	}
	if !strings.Contains(in, `"uniqueItems":true`) {
		t.Fatal("input modified")
	}
}

func TestNewLoweringRejects(t *testing.T) {
	if _, err := NewLowering([]string{"nope"}, nil); err == nil {
		t.Fatal("unknown op accepted")
	}
	if _, err := NewLowering(nil, []string{"type"}); err == nil {
		t.Fatal("dropping type accepted")
	}
}

func TestHasKeyword(t *testing.T) {
	if !HasKeyword(json.RawMessage(`{"properties":{"a":{"additionalProperties":false}}}`), "additionalProperties") {
		t.Fatal("nested keyword not found")
	}
	if HasKeyword(json.RawMessage(`{"properties":{"additionalProperties":{"type":"string"}}}`), "additionalProperties") {
		t.Fatal("property name taken for a keyword")
	}
}
