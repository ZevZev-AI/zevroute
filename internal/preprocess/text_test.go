package preprocess

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

func textPipeline(t *testing.T, spec string) *config.CPreprocessor {
	t.Helper()
	doc := `
schema_version: 1
preprocessors:
  p: ` + spec + `
providers:
  pa: {dialect: openai, base_url: "http://x/v1"}
targets:
  a: {provider: pa, model: m, preprocess: {pipeline: p}}
scenes:
  s:
    budget_ms: 3000
    chain: [{name: s1, candidates: [{target: a}]}]
`
	snap, err := config.Load([]byte(doc), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	return snap.Targets["a"].Preprocess.Steps[0]
}

func TestRedactBuiltins(t *testing.T) {
	p := textPipeline(t, `{kind: text, redact: {builtins: [email, phone, cn_id, card, ipv4, secret_key]}}`)
	for in, want := range map[string]string{
		"mail me at li.lei+x@mail.example.com.cn now":         "mail me at [email] now",
		"call 13812345678 or +86 13912345678":                 "call [phone] or [phone]",
		"intl +4915112345678":                                 "intl [phone]",
		"id 11010519491231002X ok":                            "id [cn_id] ok",
		"card 4111 1111 1111 1111 end":                        "card [card] end",
		"not a card 1234 5678 9012 3456":                      "not a card 1234 5678 9012 3456", // fails the checksum
		"host 192.168.10.254 and 999.1.1.1":                   "host [ipv4] and 999.1.1.1",
		"key sk-abcDEF0123456789xyz and AKIAABCDEFGHIJKLMNOP": "key [secret_key] and [secret_key]",
		"order 2024 shipped":                                  "order 2024 shipped",
	} {
		if got := Redact(p, in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestApplyTextRedactsRolesAndParts(t *testing.T) {
	p := textPipeline(t, `{kind: text, redact: {builtins: [email], patterns: [{name: order, regex: "ORD-[0-9]{6}"}], replacement: "<{name}>", roles: [user, tool]}}`)
	body := `{"messages":[
		{"role":"system","content":"admin@corp.example is the operator"},
		{"role":"user","content":[{"type":"text","text":"I am a@b.io, order ORD-123456"},{"type":"image_url","image_url":{"url":"https://x/a.png"}}]},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"to\":\"x@y.io\"}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"sent to x@y.io"}],"temperature":0.2}`
	req, err := request.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	out, err := ApplyText(p, req)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out.Body["messages"])
	for _, want := range []string{"admin@corp.example is the operator", "I am <email>, order <order>", `"url":"https://x/a.png"`, `x@y.io\"}`, "sent to <email>"} {
		if !strings.Contains(got, want) {
			t.Errorf("messages lack %q: %s", want, got)
		}
	}
	if string(out.Body["temperature"]) != "0.2" || strings.Contains(string(req.Body["messages"]), "<email>") {
		t.Fatal("other fields changed or the original request was modified")
	}
}

func msgs(t *testing.T, r *request.Request) []map[string]any {
	t.Helper()
	var m []map[string]any
	if err := json.Unmarshal(r.Body["messages"], &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTrim(t *testing.T) {
	p := textPipeline(t, `{kind: text, trim: {max_chars: 120, keep_last: 2}}`)
	long := strings.Repeat("x", 40)
	body := `{"messages":[
		{"role":"system","content":"` + long + `"},
		{"role":"user","content":"` + long + `1"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"` + long + `"},
		{"role":"user","content":"` + long + `2"},
		{"role":"assistant","content":"short"},
		{"role":"user","content":"q"}]}`
	req, _ := request.Parse([]byte(body))
	out, err := ApplyText(p, req)
	if err != nil {
		t.Fatal(err)
	}
	m := msgs(t, out)
	var roles []string
	for _, x := range m {
		roles = append(roles, x["role"].(string))
	}
	// The oldest turn goes with its tool call and result; the kept history
	// starts with a user message; system stays.
	if strings.Join(roles, ",") != "system,user,assistant,user" || m[1]["content"] != long+"2" {
		t.Fatalf("roles = %v, messages = %v", roles, m)
	}

	// Within budget: unchanged.
	small, _ := request.Parse([]byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	if out, _ := ApplyText(p, small); len(msgs(t, out)) != 1 {
		t.Fatal("small request trimmed")
	}
	// The kept messages alone exceed the budget.
	huge, _ := request.Parse([]byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("y", 200) + `"}]}`))
	if _, err := ApplyText(p, huge); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestTextPreprocessorRejections(t *testing.T) {
	base := `
schema_version: 1
preprocessors:
  t1: {kind: text, redact: {builtins: [email]}}
  m1: {kind: media, backends: [{name: local}]}
  m2: {kind: media, backends: [{name: local}]}
  %s
providers:
  pa: {dialect: openai, base_url: "http://x/v1"}
targets:
  a: {provider: pa, model: m, preprocess: %s}
scenes:
  s:
    budget_ms: 3000
    chain: [{name: s1, candidates: [{target: a}]}]
`
	for _, c := range []struct{ extra, tp, want string }{
		{"bad: {kind: text}", "{pipeline: t1}", "needs redact or trim"},
		{"bad: {kind: text, redact: {builtins: [ssn]}}", "{pipeline: t1}", "unknown redact builtin"},
		{"bad: {kind: text, redact: {patterns: [{name: x, regex: 'a('}]}}", "{pipeline: t1}", "bad regex"},
		{"bad: {kind: text, redact: {patterns: [{name: x, regex: 'a*'}]}}", "{pipeline: t1}", "empty string"},
		{"bad: {kind: text, trim: {max_chars: 10}}", "{pipeline: t1}", "max_chars"},
		{"bad: {kind: text, redact: {builtins: [email]}, backends: [{name: l}]}", "{pipeline: t1}", "only apply to media"},
		{"bad: {kind: media, backends: [{name: l}], trim: {max_chars: 1000}}", "{pipeline: t1}", "belong to text"},
		{"", "{pipeline: t1, output: inline_base64}", "only applies to media"},
		{"", "{pipelines: [t1, m1, m2], output: inline_base64}", "at most one media"},
		{"", "{pipeline: t1, pipelines: [m1], output: inline_base64}", "exclusive"},
		{"", "{pipelines: [t1, t1]}", "repeated"},
	} {
		doc := strings.Replace(strings.Replace(base, "%s", c.extra, 1), "%s", c.tp, 1)
		_, err := config.Load([]byte(doc), "r", 1, "test")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: err = %v, want %q", c.extra, c.tp, err, c.want)
		}
	}
}
