package mapping

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustOps(t *testing.T, yamlish string) Ops {
	t.Helper()
	var specs []OpSpec
	if err := json.Unmarshal([]byte(yamlish), &specs); err != nil {
		t.Fatal(err)
	}
	ops, err := CompileOps(specs)
	if err != nil {
		t.Fatal(err)
	}
	return ops
}

func TestPaths(t *testing.T) {
	for in, want := range map[string]string{
		`$.a.b[0].c`:   `$.a.b[0].c`,
		`$["x y"].z`:   `$["x y"].z`,
		`$.a['k-1']`:   `$.a.k-1`,
		`$.list[*].id`: `$.list[*].id`,
	} {
		p, err := ParsePath(in, true)
		if err != nil || p.String() != want {
			t.Errorf("%s -> %v %v", in, p, err)
		}
	}
	for _, bad := range []string{"a.b", "$", "$.a[", "$.a[x]", "$..a", "$.a[-1]"} {
		if _, err := ParsePath(bad, true); err == nil {
			t.Errorf("%s must be rejected", bad)
		}
	}
	if _, err := ParsePath("$.a[*]", false); err == nil {
		t.Error("wildcard must be refused where not allowed")
	}
	doc, _ := DecodeObject([]byte(`{"data":[{"id":"m1"},{"id":"m2"},{"x":1}]}`))
	p, _ := ParsePath("$.data[*].id", true)
	if got := p.All(doc); len(got) != 2 || got[0] != "m1" || got[1] != "m2" {
		t.Fatalf("All = %v", got)
	}
}

func TestOpsApply(t *testing.T) {
	ops := mustOps(t, `[
	  {"op":"move","from":"$.zr_native.media_resolution","to":"$.generationConfig.mediaResolution","map":{"low":"MEDIA_RESOLUTION_LOW"}},
	  {"op":"default","path":"$.generationConfig.maxOutputTokens","value":8192},
	  {"op":"default","path":"$.generationConfig.temperature","value":1},
	  {"op":"set","path":"$.safetySettings","value":[{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"BLOCK_NONE"}],"when":"scene == 'moderation'"},
	  {"op":"rename","from":"$.old","to":"$.renamed.deep"},
	  {"op":"copy","from":"$.keep","to":"$.copied"},
	  {"op":"delete","path":"$.generationConfig.seed"},
	  {"op":"map","path":"$.tier","map":{"fast":"priority"}},
	  {"op":"delete","path":"$.missing.path"}
	]`)
	body, _ := DecodeObject([]byte(`{"generationConfig":{"temperature":0.2,"seed":7},"old":"v","keep":12345678901234567890,"tier":"fast"}`))
	in := Input{
		Native: map[string]json.RawMessage{"media_resolution": json.RawMessage(`"low"`)},
		Vars:   RequestVars{Scene: "moderation"},
	}
	if err := ops.Apply(body, in); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(body)
	got := string(out)
	for _, want := range []string{
		`"mediaResolution":"MEDIA_RESOLUTION_LOW"`, `"maxOutputTokens":8192`, `"temperature":0.2`,
		`"safetySettings":[{"category":"HARM_CATEGORY_HATE_SPEECH"`, `"renamed":{"deep":"v"}`,
		`"keep":12345678901234567890`, `"copied":12345678901234567890`, `"tier":"priority"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	for _, gone := range []string{`"old"`, `"seed"`, `"missing"`} {
		if strings.Contains(got, gone) {
			t.Errorf("%s should be gone: %s", gone, got)
		}
	}
	// The when condition is false for another scene.
	body2, _ := DecodeObject([]byte(`{}`))
	if err := ops.Apply(body2, Input{Vars: RequestVars{Scene: "other"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := body2["safetySettings"]; ok {
		t.Fatal("when=false must skip the op")
	}
	// Constants are cloned per request.
	body2["generationConfig"].(map[string]any)["maxOutputTokens"] = "changed"
	body3, _ := DecodeObject([]byte(`{}`))
	_ = ops.Apply(body3, Input{})
	if body3["generationConfig"].(map[string]any)["maxOutputTokens"] != json.Number("8192") {
		t.Fatal("compiled values must not be aliased between requests")
	}
}

func TestOpCompileErrors(t *testing.T) {
	cases := map[string]string{
		`[{"op":"explode","path":"$.a"}]`:                          "unknown op",
		`[{"op":"set","path":"$.a"}]`:                              "value is required",
		`[{"op":"set","path":"$.zr_native.x","value":1}]`:          "cannot write",
		`[{"op":"move","from":"$.zr_native.a.b","to":"$.x"}]`:      "flat",
		`[{"op":"set","path":"$.a","value":1,"when":"scene + 1"}]`: "condition",
		`[{"op":"set","path":"$.a","value":1,"when":"scene"}]`:     "boolean",
		`[{"op":"delete","path":"$.a","map":{"x":"y"}}]`:           "map only applies",
	}
	for in, want := range cases {
		var specs []OpSpec
		_ = json.Unmarshal([]byte(in), &specs)
		if _, err := CompileOps(specs); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", in, err, want)
		}
	}
}

func TestResponseConditions(t *testing.T) {
	c, err := CompileResponse(`status == 429 || (status == 200 && body.contains('"code":503')) || header['x-ratelimit-remaining'] == '0'`)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []ResponseVars{
		{Status: 429},
		{Status: 200, Body: `{"error":{"code":503}}`},
		{Status: 400, Header: map[string]string{"x-ratelimit-remaining": "0"}},
	} {
		if ok, err := c.EvalResponse(v); !ok || err != nil {
			t.Errorf("%+v: %v %v", v, ok, err)
		}
	}
	if ok, _ := c.EvalResponse(ResponseVars{Status: 200, Body: "fine"}); ok {
		t.Error("must not match")
	}
	// Missing header keys are an evaluation error, treated as no match by
	// callers; has() is the safe form.
	c2, _ := CompileResponse(`has(header.retry) && header.retry == '1'`)
	if ok, err := c2.EvalResponse(ResponseVars{}); ok || err != nil {
		t.Errorf("has() form: %v %v", ok, err)
	}
}

func TestTemplate(t *testing.T) {
	got, err := Template("/openai/deployments/{model}/chat?api-version={v}", map[string]string{"model": "gpt", "v": "1"})
	if err != nil || got != "/openai/deployments/gpt/chat?api-version=1" {
		t.Fatal(got, err)
	}
	if _, err := Template("/x/{nope}", map[string]string{}); err == nil {
		t.Fatal("unknown variables must fail")
	}
}
