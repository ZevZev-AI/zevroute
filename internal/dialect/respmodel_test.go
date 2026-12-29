package dialect

import (
	"strings"
	"testing"
)

func TestDropEmptyGeminiParts(t *testing.T) {
	in := `{"systemInstruction":{"parts":[{"text":""}]},"contents":[` +
		`{"role":"user","parts":[{"text":""},{"text":"hi"}]},` +
		`{"role":"model","parts":[{"text":""}]},` +
		`{"role":"model","parts":[{"text":"","thoughtSignature":"sig"}]}]}`
	out, err := dropEmptyGeminiParts([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, "systemInstruction") || strings.Count(s, `"role"`) != 2 || !strings.Contains(s, `"thoughtSignature":"sig"`) || !strings.Contains(s, `"text":"hi"`) {
		t.Fatalf("got %s", s)
	}
	clean := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	if out, _ := dropEmptyGeminiParts([]byte(clean)); string(out) != clean {
		t.Fatalf("clean body changed: %s", out)
	}
}

func TestWithModel(t *testing.T) {
	if got := string(withModel([]byte(`{"id":"x","model":"up"}`), "logical")); got != `{"id":"x","model":"logical"}` {
		t.Fatalf("got %s", got)
	}
	if got := string(withModel([]byte(`{"id":"x"}`), "logical")); got != `{"id":"x"}` {
		t.Fatalf("no model field: %s", got)
	}
	m := &modelStream{model: "logical"}
	frames := m.rewrite([][]byte{[]byte("data: {\"model\":\"up\"}\n\n"), doneFrame})
	if string(frames[0]) != "data: {\"model\":\"logical\"}\n\n" || string(frames[1]) != string(doneFrame) {
		t.Fatalf("frames %q", frames)
	}
}
