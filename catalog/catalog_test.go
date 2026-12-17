package catalog

import "testing"

func TestLookupModel(t *testing.T) {
	cases := map[string]string{
		"gpt-4o-mini":              "gpt-4o-mini",
		"gpt-4o-2024-08-06":        "gpt-4o",
		"claude-sonnet-4-20250514": "claude-sonnet-4",
		"gemini-2.5-flash-lite":    "gemini-2.5-flash",
		"GPT-4.1-mini":             "gpt-4.1",
	}
	for id, want := range cases {
		m, ok := LookupModel(id)
		if !ok || m.Name != want {
			t.Errorf("%s -> %q %v, want %q", id, m.Name, ok, want)
		}
	}
	if _, ok := LookupModel("some-unknown-model"); ok {
		t.Error("unknown model matched")
	}
	if len(Models()) < 8 {
		t.Errorf("library has %d models", len(Models()))
	}
}
