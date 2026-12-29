package dialect

import (
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

func TestSummarizeError(t *testing.T) {
	long := strings.Repeat("word ", 100)
	for name, c := range map[string]struct {
		body string
		want telemetry.ErrorSummary
	}{
		"openai": {`{"error":{"code":"rate_limit_exceeded","type":"requests","message":"Rate limit reached for key sk-proj-ABCDEFGH12345678"}}`,
			telemetry.ErrorSummary{Code: "rate_limit_exceeded", Type: "requests", Message: "Rate limit reached for key <redacted>"}},
		"anthropic": {`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			telemetry.ErrorSummary{Type: "overloaded_error", Message: "Overloaded"}},
		"gemini": {`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for user@example.com, see https://ai.example.dev/q?key=AIzaSyA1234567890abcdefghijk"}}`,
			telemetry.ErrorSummary{Code: "429", Type: "RESOURCE_EXHAUSTED", Message: "Quota exceeded for <email>, see https://ai.example.dev/q?<redacted>"}},
		"echoed input": {`{"error":{"message":"Invalid value \"please summarise my private notes about the merger\" at messages[0]"}}`,
			telemetry.ErrorSummary{Message: `Invalid value "…" at messages[0]`}},
		"bad code": {`{"error":{"code":"has space; DROP","type":"` + strings.Repeat("x", 80) + `","message":"m"}}`,
			telemetry.ErrorSummary{Message: "m"}},
		"html":   {`<html><body><h1>502 Bad Gateway</h1>   <p>nginx</p></body></html>`, telemetry.ErrorSummary{Message: "502 Bad Gateway nginx"}},
		"long":   {long, telemetry.ErrorSummary{Message: strings.TrimSpace(long)[:200] + "…"}},
		"empty":  {``, telemetry.ErrorSummary{}},
		"bearer": {`upstream said: Authorization Bearer abc.def.ghi rejected`, telemetry.ErrorSummary{Message: "upstream said: Authorization Bearer <redacted> rejected"}},
	} {
		got := summarizeError([]byte(c.body), "the-key-value")
		if got == nil {
			got = &telemetry.ErrorSummary{}
		}
		if *got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, *got, c.want)
		}
	}
	// The key in use is removed even when it does not look like one.
	if got := summarizeError([]byte(`{"error":{"message":"bad key the-key-value"}}`), "the-key-value"); got.Message != "bad key <key>" {
		t.Errorf("key: %+v", got)
	}
	// Only the first 4 KiB are read: a longer JSON body is cut and kept as
	// (redacted, truncated) text.
	big := `{"error":{"message":"` + strings.Repeat("a ", 3000) + `"}}`
	if got := summarizeError([]byte(big)); got == nil || got.Code != "" || len([]rune(got.Message)) != 201 {
		t.Errorf("long body: %+v", got)
	}
}

func TestFrameUsage(t *testing.T) {
	u, ok := frameUsage([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\n"))
	if !ok || u != (Usage{Input: 9, Output: 2, CachedInput: 4}) {
		t.Fatalf("usage %+v %v", u, ok)
	}
	if _, ok := frameUsage([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"usage\"}}]}\n\n")); ok {
		t.Fatal("content mentioning usage read as usage")
	}
}
