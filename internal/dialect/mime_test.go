package dialect

import (
	"encoding/json"
	"testing"
)

func TestExplicitPartMIME(t *testing.T) {
	content := json.RawMessage(`[
		{"type":"image_url","image_url":{"url":"https://cdn.example.com/a.bin","mime_type":"image/webp"}},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD","mime_type":"image/heic"}},
		{"type":"video_url","video_url":{"url":"gs://b/clip","mime_type":"video/webm"}},
		{"type":"image_url","image_url":{"url":"https://cdn.example.com/b.png"}}]`)
	gm, err := geminiParts(content)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"image/webp", "image/heic", "video/webm", "image/png"}
	for i, p := range gm {
		var m map[string]any
		for _, k := range []string{"fileData", "inlineData"} {
			if v, ok := p[k].(map[string]any); ok {
				m = v
			}
		}
		if m["mimeType"] != want[i] {
			t.Errorf("gemini part %d: %v, want %s", i, p, want[i])
		}
	}
	an, err := anthropicBlocks(json.RawMessage(`[
		{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD","mime_type":"image/webp"}},
		{"type":"image_url","image_url":{"url":"https://cdn.example.com/a.bin","mime_type":"image/webp"}}]`))
	if err != nil {
		t.Fatal(err)
	}
	if src := an[0]["source"].(map[string]any); src["media_type"] != "image/webp" {
		t.Errorf("anthropic base64 source: %v", src)
	}
	if src := an[1]["source"].(map[string]any); src["type"] != "url" || src["media_type"] != nil {
		t.Errorf("anthropic url source: %v", src)
	}
	stripped, err := stripPartMIME(json.RawMessage(`[{"role":"user","content":[{"type":"image_url","image_url":{"url":"u","mime_type":"image/webp"}}]},{"role":"user","content":"hi"}]`))
	if err != nil || string(stripped) != `[{"content":[{"image_url":{"url":"u"},"type":"image_url"}],"role":"user"},{"content":"hi","role":"user"}]` {
		t.Fatalf("stripPartMIME: %s %v", stripped, err)
	}
}
