package dialect

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/spool"
)

// Context cache modes (design §8.2).
const (
	// CacheExplicit: the upstream creates a cache object first and requests
	// reference it (Gemini cachedContents).
	CacheExplicit = "explicit"
	// CacheMarker: requests mark the cacheable prefix; the upstream caches
	// on its own (Anthropic cache_control). No registry needed.
	CacheMarker = "marker"
)

// CacheUse tells one attempt how to use the context cache.
type CacheUse struct {
	Mode string
	// Prefix is the number of non-system messages in the cached part.
	Prefix int
	// Ref is the explicit cache reference ("" sends the full prompt).
	Ref string
}

// DetailCacheMiss marks an upstream rejection of a cache reference that no
// longer exists; the executor may resend once with the full prompt.
const DetailCacheMiss = "context_cache_miss"

// CacheMode reports how target t caches, "" when it cannot.
func CacheMode(t *config.CTarget) string {
	d := t.Provider.Dialect
	fam := "openai"
	if d != nil {
		fam = d.Family
	}
	switch fam {
	case "anthropic":
		return CacheMarker
	case "gemini":
		// Explicit caches live next to the standard paths; a dialect with
		// custom endpoints has them only where it says (cache_path).
		if d != nil && (d.Path != "" || d.StreamPath != "") && d.CachePath == "" {
			return ""
		}
		return CacheExplicit
	}
	return ""
}

// isCached reports which messages form the cached part: every system or
// developer message plus the first prefix other messages.
func isCached(msgs []oaMessage, prefix int) []bool {
	out := make([]bool, len(msgs))
	n := 0
	for i, m := range msgs {
		if m.Role == "system" || m.Role == "developer" {
			out[i] = true
			continue
		}
		if n < prefix {
			out[i] = true
		}
		n++
	}
	return out
}

// CachePart identifies the cached part of call's request: a key that
// changes whenever the cached content or the upstream model changes, and an
// estimated token count. ok is false when there is nothing to cache or the
// request cannot use an explicit cache (tools must live in the cache, and
// spooled media cannot).
func CachePart(call Call, mode string, prefix int) (key string, tokens int, ok bool) {
	// The prompt variant is part of what gets cached.
	pr, err := withPrompt(call.Req, call.Prompt)
	if err != nil {
		return "", 0, false
	}
	req, err := decodeRequest(pr)
	if err != nil {
		return "", 0, false
	}
	if mode == CacheExplicit && len(req.Tools) > 0 {
		return "", 0, false
	}
	cached := isCached(req.Messages, prefix)
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", call.Target.Name, call.Target.Model)
	if call.Key.BaseURL != "" {
		// A key with its own address has its own caches.
		fmt.Fprintf(h, "base\x00%s\x00", call.Key.BaseURL)
	}
	chars, any := 0, false
	for i, m := range req.Messages {
		if !cached[i] {
			continue
		}
		any = true
		raw, _ := json.Marshal(m)
		if mode == CacheExplicit && spool.Has(raw) {
			// Spooled media is request-scoped (its marker differs on every
			// request and its file is gone once the request ends): such a
			// prefix can neither be shared nor built in the background.
			// Marker caches are fine: the body is expanded when sent.
			return "", 0, false
		}
		h.Write(raw)
		chars += len(m.Content)
	}
	if !any {
		return "", 0, false
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:16]), chars / 4, true
}

// CreateCache creates an explicit cache holding call's cached part and
// returns its reference and expiry.
func (c *Client) CreateCache(ctx context.Context, call Call, prefix int, ttl time.Duration) (string, time.Time, error) {
	if CacheMode(call.Target) != CacheExplicit {
		return "", time.Time{}, errors.New("target has no explicit cache")
	}
	call.Cache = nil
	rd, err := Render(call)
	if err != nil {
		return "", time.Time{}, err
	}
	pr, err := withPrompt(call.Req, call.Prompt)
	if err != nil {
		return "", time.Time{}, err
	}
	req, err := decodeRequest(pr)
	if err != nil {
		return "", time.Time{}, err
	}
	cached := isCached(req.Messages, prefix)
	var part []oaMessage
	for i, m := range req.Messages {
		if cached[i] {
			part = append(part, m)
		}
	}
	system, contents, err := geminiContents(part)
	if err != nil {
		return "", time.Time{}, err
	}
	model := "models/" + strings.TrimPrefix(rd.Model, "models/")
	cachePath := "/cachedContents"
	if d := call.Target.Provider.Dialect; d != nil {
		vars := withVar(call.Target.Provider.Vars, "model", strings.TrimPrefix(rd.Model, "models/"))
		if d.CacheModel != "" {
			if model, err = mapping.Template(d.CacheModel, vars); err != nil {
				return "", time.Time{}, err
			}
		}
		if d.CachePath != "" {
			if cachePath, err = mapping.Template(d.CachePath, vars); err != nil {
				return "", time.Time{}, err
			}
		}
	}
	body := map[string]any{"model": model, "ttl": fmt.Sprintf("%ds", int(ttl.Seconds()))}
	if len(system) > 0 {
		body["systemInstruction"] = map[string]any{"parts": []gmPart{{"text": strings.Join(system, "\n\n")}}}
	}
	if len(contents) > 0 {
		body["contents"] = contents
	}
	data, _ := json.Marshal(body)
	u, err := url.Parse(rd.URL)
	if err != nil {
		return "", time.Time{}, err
	}
	base, err := url.Parse(baseURL(call) + cachePath)
	if err != nil {
		return "", time.Time{}, err
	}
	base.RawQuery = u.RawQuery // query-style auth
	rb, size, err := c.Spool.Expand(data)
	if err != nil {
		return "", time.Time{}, err
	}
	defer rb.Close()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, base.String(), rb)
	if err != nil {
		return "", time.Time{}, err
	}
	hreq.ContentLength = size
	hreq.Header = rd.Header.Clone()
	hreq.Header.Del("Accept")
	if err := c.authorizeToken(ctx, hreq.Header, rd.token); err != nil {
		return "", time.Time{}, err
	}
	if err := c.signRequest(hreq, rd.token, data); err != nil {
		return "", time.Time{}, err
	}
	resp, err := c.HTTP.Do(hreq)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("create cache: HTTP %d: %.200s", resp.StatusCode, raw)
	}
	var out struct {
		Name       string    `json:"name"`
		ExpireTime time.Time `json:"expireTime"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Name == "" {
		return "", time.Time{}, fmt.Errorf("create cache: unexpected response %.200s", raw)
	}
	if out.ExpireTime.IsZero() {
		out.ExpireTime = time.Now().Add(ttl)
	}
	return out.Name, out.ExpireTime, nil
}

// cacheMiss reports whether a rejection is about a cache reference.
func cacheMiss(call Call, status int, body []byte) bool {
	if call.Cache == nil || call.Cache.Ref == "" || status < 400 || status >= 500 {
		return false
	}
	return bytes.Contains(bytes.ToLower(body), []byte("cachedcontent"))
}
