package dialect

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// Upstream error summaries go into traces and logs, which must not carry
// request content or credentials: only the error's code, type and a short
// redacted message are kept.
const (
	maxSummaryBody    = 4 << 10
	maxSummaryMessage = 200
	maxSummaryCode    = 64
)

var (
	reQuoted = regexp.MustCompile("\"[^\"]{24,}\"|'[^']{24,}'|`[^`]{24,}`")
	reURL    = regexp.MustCompile(`(?i)\b(https?|wss?)://[^\s"'<>?#]+(\?[^\s"'<>#]*)?`)
	reEmail  = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	reBearer = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reKey    = regexp.MustCompile(`\b(sk|pk|rk|ak|key)[-_][A-Za-z0-9_-]{8,}|\bAIza[0-9A-Za-z_-]{20,}|\bAKIA[0-9A-Z]{16}\b|\b[A-Za-z0-9+/_=-]{32,}`)
	reSpace  = regexp.MustCompile(`\s+`)
	reCode   = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)
	reTag    = regexp.MustCompile(`<[^>]*>`)
)

// Redact removes credentials, URL query strings, e-mail addresses and long
// quoted spans (where upstreams echo request content) from s; secrets are
// values known to be sensitive (the key in use) and are removed verbatim.
func Redact(s string, secrets ...string) string {
	for _, v := range secrets {
		if len(v) >= 4 {
			s = strings.ReplaceAll(s, v, "<key>")
		}
	}
	s = reQuoted.ReplaceAllStringFunc(s, func(q string) string { return q[:1] + "…" + q[len(q)-1:] })
	s = reURL.ReplaceAllStringFunc(s, func(u string) string {
		if base, _, ok := strings.Cut(u, "?"); ok {
			return base + "?<redacted>"
		}
		return u
	})
	s = reEmail.ReplaceAllString(s, "<email>")
	s = reBearer.ReplaceAllString(s, "$1 <redacted>")
	s = reKey.ReplaceAllStringFunc(s, func(k string) string {
		if strings.HasPrefix(k, "<") {
			return k
		}
		return "<redacted>"
	})
	return strings.TrimSpace(reSpace.ReplaceAllString(s, " "))
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// summarizeError reads the gist of an upstream error body: the OpenAI
// ({"error": {"code", "type", "message"}}), Anthropic ({"type": "error",
// "error": {"type", "message"}}) and Gemini ({"error": {"code", "status",
// "message"}}) shapes, or the leading text of anything else. Only the first
// 4 KiB are read. nil when nothing is left.
func summarizeError(body []byte, secrets ...string) *telemetry.ErrorSummary {
	if len(body) > maxSummaryBody {
		body = body[:maxSummaryBody]
	}
	var out telemetry.ErrorSummary
	var doc map[string]any
	if json.Unmarshal(body, &doc) == nil {
		obj := doc
		switch e := doc["error"].(type) {
		case map[string]any:
			obj = e
		case string:
			obj = map[string]any{"message": e}
		}
		out.Code = errScalar(obj["code"])
		out.Type = errScalar(obj["type"])
		if out.Type == "" {
			out.Type = errScalar(obj["status"])
		}
		if out.Type == "error" {
			out.Type = ""
		}
		out.Message, _ = obj["message"].(string)
	} else if !json.Valid(body) {
		// Text or HTML: keep its leading words.
		out.Message = string(body)
		out.Message = reTag.ReplaceAllString(out.Message, " ")
	}
	out.Code = safeCode(out.Code, secrets)
	out.Type = safeCode(out.Type, secrets)
	out.Message = truncate(Redact(out.Message, secrets...), maxSummaryMessage)
	if out == (telemetry.ErrorSummary{}) {
		return nil
	}
	return &out
}

// safeCode keeps short identifier-like codes and drops anything else.
func safeCode(s string, secrets []string) string {
	if s == "" || len(s) > maxSummaryCode || !reCode.MatchString(s) {
		return ""
	}
	if r := Redact(s, secrets...); r != s {
		return ""
	}
	return s
}

func errScalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}
