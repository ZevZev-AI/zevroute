package server_test

import (
	"encoding/json"
	"testing"

	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

func TestPromptVariantsApplyPerTarget(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 503})
	h.mock.Set("m-b", mockupstream.Behavior{Status: 503})
	body := `{"messages":[{"role":"system","content":"You moderate comments."},{"role":"user","content":"hi"}]}`
	r := h.call("prompted", body)
	expect(t, r, 200, "an", "L4")

	// a has no variant: the caller's messages go through unchanged.
	if got := messages(t, h.mock.LastBody("m-a")); len(got) != 2 || got[0]["content"] != "You moderate comments." {
		t.Fatalf("a got %v", got)
	}
	// b prepends; the variant does not leak into a or back into the request.
	got := messages(t, h.mock.LastBody("m-b"))
	if len(got) != 2 || got[0]["role"] != "system" || got[0]["content"] != "Answer with one JSON object and nothing else.\n\nYou moderate comments." || got[1]["content"] != "hi" {
		t.Fatalf("b got %v", got)
	}
	// an (Anthropic) replaces: the system prompt becomes the variant alone.
	var an struct {
		System   any              `json:"system"`
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(h.mock.LastBody("claude-x"), &an); err != nil {
		t.Fatal(err)
	}
	if sys, _ := json.Marshal(an.System); string(sys) != `"Be terse."` && string(sys) != `[{"text":"Be terse.","type":"text"}]` {
		t.Fatalf("anthropic system = %s", sys)
	}
	if len(an.Messages) != 1 {
		t.Fatalf("anthropic messages = %v", an.Messages)
	}
}

func messages(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var b struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return b.Messages
}
