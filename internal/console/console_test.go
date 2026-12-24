package console

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/release"
	"github.com/ZevZev-AI/zevroute/internal/secrets"
)

const prefix = "/zevroute/v1"

const base = `
schema_version: 1
providers:
  p: {dialect: openai, base_url: "http://u/v1", tags: [discount]}
targets:
  t: {provider: p, model: gpt-4o-mini}
scenes:
  s:
    budget_ms: 3000
    chain:
      - {name: one, select: {tags: [discount]}}
`

type client struct {
	t   *testing.T
	url string
}

func (c client) do(token, method, path string, body any) (int, map[string]any, []any) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.url+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var obj map[string]any
	var arr []any
	if json.Unmarshal(data, &obj) != nil {
		_ = json.Unmarshal(data, &arr)
	}
	return resp.StatusCode, obj, arr
}

const (
	viewerTok   = "viewer-token-0000000000"
	operatorTok = "operator-token-000000000"
	adminTok    = "admin-token-00000000000"
)

func setup(t *testing.T) (client, *kv.Mem) {
	t.Helper()
	ctx := context.Background()
	mem := kv.NewMem()
	kp, _ := secrets.GenerateKeyPair(time.Now())
	_ = secrets.Init(ctx, mem, prefix, kp, time.Now())
	m := &release.Manager{Store: mem, Prefix: prefix}
	if _, err := m.Publish(ctx, release.PublishInput{Release: "r1", Document: []byte(base)}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{Store: mem, Prefix: prefix, Users: []User{
		{Name: "vera", Token: viewerTok, Role: Viewer},
		{Name: "otto", Token: operatorTok, Role: Operator},
		{Name: "ada", Token: adminTok, Role: Admin},
	}}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	return client{t, hs.URL}, mem
}

func TestAuthAndRoles(t *testing.T) {
	c, _ := setup(t)
	if code, _, _ := c.do("", "GET", "/api/me", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _, _ := c.do("wrong-token-000000000", "GET", "/api/me", nil); code != 401 {
		t.Fatalf("bad token: %d", code)
	}
	if code, me, _ := c.do(viewerTok, "GET", "/api/me", nil); code != 200 || me["role"] != "viewer" {
		t.Fatalf("me = %d %v", code, me)
	}
	sw := map[string]any{"type": "disable_target", "target": "t", "reason": "x", "ttl": "30m"}
	if code, _, _ := c.do(viewerTok, "POST", "/api/switches", sw); code != 403 {
		t.Fatalf("viewer set switch: %d", code)
	}
	if code, _, _ := c.do(operatorTok, "POST", "/api/rollback", map[string]any{}); code != 403 {
		t.Fatalf("operator rollback: %d", code)
	}
	sw["ttl"] = "none"
	if code, _, _ := c.do(operatorTok, "POST", "/api/switches", sw); code != 403 {
		t.Fatalf("operator ttl none: %d", code)
	}
	// The UI is served with a strict CSP.
	resp, err := http.Get(c.url + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "ZevRoute Console") || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatal("index not served with CSP")
	}
}

func TestOnboardSwitchAndRelease(t *testing.T) {
	c, mem := setup(t)
	ctx := context.Background()
	add := map[string]any{"name": "acme", "base_url": "http://acme/v1", "models": []string{"gpt-4o-mini"}, "tags": []string{"discount"},
		"keys": []string{"sk-acme-secret-0001"}, "dry_run": true}
	code, res, _ := c.do(operatorTok, "POST", "/api/providers", add)
	if code != 200 || res["release"] != nil || len(res["diff"].([]any)) == 0 {
		t.Fatalf("dry run = %d %v", code, res)
	}
	if _, ok, _ := mem.Get(ctx, secrets.SecretKey(prefix, "acme-k1")); ok {
		t.Fatal("dry run stored a key")
	}
	add["dry_run"] = false
	code, res, _ = c.do(operatorTok, "POST", "/api/providers", add)
	if code != 200 || res["release"] == nil {
		t.Fatalf("add = %d %v", code, res)
	}
	raw, ok, _ := mem.Get(ctx, secrets.SecretKey(prefix, "acme-k1"))
	if !ok || bytes.Contains(raw, []byte("sk-acme-secret")) {
		t.Fatal("key not sealed")
	}
	_, _, providers := c.do(viewerTok, "GET", "/api/providers", nil)
	if len(providers) != 2 || strings.Contains(mustJSON(providers), "sk-acme") {
		t.Fatalf("providers = %v", providers)
	}
	// Operators cannot promote to traffic; admins cannot promote unprobed channels.
	if code, _, _ := c.do(operatorTok, "POST", "/api/providers/acme/status", map[string]any{"status": "enabled"}); code != 403 {
		t.Fatalf("operator promote: %d", code)
	}
	if code, res, _ := c.do(adminTok, "POST", "/api/providers/acme/status", map[string]any{"status": "enabled"}); code != 422 || !strings.Contains(res["error"].(string), "never probed") {
		t.Fatalf("unprobed promote: %d %v", code, res)
	}
	if code, res, _ := c.do(adminTok, "POST", "/api/providers/acme/status", map[string]any{"status": "enabled", "force": true}); code != 200 {
		t.Fatalf("forced promote: %d %v", code, res)
	}
	// No gateway registered: the probe cannot run.
	if code, _, _ := c.do(operatorTok, "POST", "/api/providers/acme/test", nil); code != 503 {
		t.Fatalf("probe without gateway: %d", code)
	}
	if code, _, _ := c.do(operatorTok, "POST", "/api/providers/acme/models", nil); code != 503 {
		t.Fatalf("models without gateway: %d", code)
	}
	// acme takes traffic now: adding targets needs force, and force needs admin.
	more := map[string]any{"models": []string{"gpt-4o"}}
	if code, res, _ := c.do(operatorTok, "POST", "/api/providers/acme/models/add", more); code != 400 || !strings.Contains(res["error"].(string), "before they are probed") {
		t.Fatalf("add models to enabled: %d %v", code, res)
	}
	more["force"] = true
	if code, _, _ := c.do(operatorTok, "POST", "/api/providers/acme/models/add", more); code != 403 {
		t.Fatalf("operator force: %d", code)
	}
	if code, res, _ := c.do(adminTok, "POST", "/api/providers/acme/models/add", more); code != 200 || res["release"] == nil || !strings.Contains(mustJSON(res["notes"]), "acme-gpt-4o") {
		t.Fatalf("admin force: %d %v", code, res)
	}

	// Switches: validated against the active release, audited, deletable.
	code, res, _ = c.do(operatorTok, "POST", "/api/switches", map[string]any{"type": "disable_target", "target": "nope", "reason": "x"})
	if code != 400 || !strings.Contains(res["error"].(string), "unknown target") {
		t.Fatalf("bad switch: %d %v", code, res)
	}
	code, res, _ = c.do(operatorTok, "POST", "/api/switches", map[string]any{"type": "disable_target", "target": "acme-gpt-4o-mini", "reason": "spike", "ttl": "30m"})
	if code != 200 || res["by"] != "otto" || res["expires_at"] == nil {
		t.Fatalf("set switch: %d %v", code, res)
	}
	id := res["id"].(string)
	if _, _, list := c.do(viewerTok, "GET", "/api/switches", nil); len(list) != 1 {
		t.Fatalf("switches = %v", list)
	}
	if code, _, _ := c.do(operatorTok, "DELETE", "/api/switches/"+id, nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}

	// Releases: validated publish, diff, rollback, audit.
	if code, res, _ := c.do(adminTok, "POST", "/api/releases", map[string]any{"document": "schema_version: 1\nbogus: 1\n"}); code != 422 {
		t.Fatalf("invalid doc: %d %v", code, res)
	}
	_, hist, _ := c.do(viewerTok, "GET", "/api/releases/r1", nil)
	doc := strings.Replace(hist["document"].(string), "budget_ms: 3000", "budget_ms: 4000", 1)
	code, res, _ = c.do(adminTok, "POST", "/api/releases", map[string]any{"document": doc, "release": "r-edit", "note": "budget"})
	if code != 200 || res["release"] != "r-edit" {
		t.Fatalf("publish: %d %v", code, res)
	}
	_, _, diff := c.do(viewerTok, "GET", "/api/diff?from=r1", nil)
	if !strings.Contains(mustJSON(diff), "budget_ms") {
		t.Fatalf("diff = %v", diff)
	}
	if code, res, _ := c.do(adminTok, "POST", "/api/rollback", map[string]any{"note": "undo"}); code != 200 || res["release"] == "r-edit" {
		t.Fatalf("rollback: %d %v", code, res)
	}
	_, _, audit := c.do(viewerTok, "GET", "/api/audit", nil)
	acts := []string{}
	for _, a := range audit {
		acts = append(acts, a.(map[string]any)["action"].(string)+"/"+str(a.(map[string]any)["by"]))
	}
	got := strings.Join(acts, " ")
	if !strings.Contains(mustJSON(audit), "forced past probe gate") {
		t.Fatalf("forced promote not marked in audit: %s", mustJSON(audit))
	}
	for _, want := range []string{"rollback/ada", "publish/ada", "switch.delete/otto", "switch.set/otto", "publish/otto"} {
		if !strings.Contains(got, want) {
			t.Fatalf("audit %q missing %q", got, want)
		}
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func str(v any) string { s, _ := v.(string); return s }

func TestLoadUsers(t *testing.T) {
	t.Setenv("ZR_T_ADMIN", "a-long-enough-token-123")
	t.Setenv("ZR_T_SHORT", "short")
	if u, err := LoadUsers([]byte("users:\n  - {name: a, role: admin, token: env://ZR_T_ADMIN}\n")); err != nil || u[0].Role != Admin {
		t.Fatal(u, err)
	}
	for _, bad := range []string{
		"users:\n  - {name: a, role: root, token: env://ZR_T_ADMIN}\n",
		"users:\n  - {name: a, role: admin, token: env://ZR_T_SHORT}\n",
		"users:\n  - {name: a, role: admin, token: plain-inline-token-0000}\n",
		"users: []\n",
	} {
		if _, err := LoadUsers([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
