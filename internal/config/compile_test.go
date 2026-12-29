package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const valid = `
schema_version: 1
providers:
  p: {dialect: openai, base_url: "https://up.example.com/v1"}
targets:
  t: {provider: p, model: m}
scenes:
  s:
    budget_ms: 1000
    chain: [{name: s1, candidates: [{target: t}]}]
`

func TestValidDocument(t *testing.T) {
	snap, err := Load([]byte(valid), "r1", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	st := snap.Scenes["s"].Chain[0]
	if st.MaxAttempts != 1 || st.MaxAttemptsPerTarget != 1 || st.MinStart.Milliseconds() != 1000 || !st.EnterOn["timeout"] {
		t.Fatalf("defaults not applied: %+v", st)
	}
}

func TestRejections(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"unknown field":             {"budget_ms: 1000", "budget_ms: 1000\n    surprise: 1", "unknown field"},
		"schema version":            {"schema_version: 1", "schema_version: 2", "unsupported schema_version"},
		"unknown target":            {"{target: t}", "{target: nope}", "unknown target"},
		"secret header":             {`base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", headers: {Authorization: x}}`, "must come from credentials"},
		"userinfo url":              {"https://up.example.com", "https://u:p@up.example.com", "base_url"},
		"inline credential":         {`base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", credentials: [{ref: "sk-plain"}]}`, "env:// or file://"},
		"bad secret id":             {`base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", credentials: [{ref: "secret://Bad/ID"}]}`, "secret://<id>"},
		"guarantee > budget":        {"candidates: [{target: t}]}", "candidates: [{target: t}], guarantee_ms: 5000}", "guarantee_ms exceeds"},
		"bad replay":                {"budget_ms: 1000", "budget_ms: 1000\n    replay: sometimes", "unknown replay"},
		"terminal enter_on":         {"candidates: [{target: t}]}", "candidates: [{target: t}], enter_on: [cancelled]}", "invalid outcome"},
		"lane without total":        {"{name: s1, candidates: [{target: t}]}", "{name: s1, pick: lane, candidates: [{target: t, weight: 30}]}", "lane weights"},
		"spillover needs adaptive":  {"candidates: [{target: t}]}", "candidates: [{target: t, spillover: t}]}", "spillover"},
		"unknown prompt":            {"budget_ms: 1000", "budget_ms: 1000\n    prompt_variants: {t: {prompt: nope}}", "unknown prompt"},
		"prompt for unknown target": {"budget_ms: 1000", "budget_ms: 1000\n    prompt_variants: {nope: {prompt: nope}}", "unknown target"},
		"shadow unknown target":     {"budget_ms: 1000", "budget_ms: 1000\n    shadow: [{name: s, target: nope, percent: 5}]", "unknown target"},
		"shadow percent":            {"budget_ms: 1000", "budget_ms: 1000\n    shadow: [{name: s, target: t, percent: 0.001}]", "two decimals"},
		"shadow durable mode":       {"budget_ms: 1000", "budget_ms: 1000\n    shadow: [{name: s, target: t, percent: 5, delivery: durable, mode: concurrent}]", "inline delivery only"},
		"shadow delivery":           {"budget_ms: 1000", "budget_ms: 1000\n    shadow: [{name: s, target: t, percent: 5, delivery: kafka}]", "inline or durable"},
		"bad prompt mode":           {"budget_ms: 1000", "budget_ms: 1000\n    prompt_variants: {t: {prompt: p, mode: rewrite}}", "mode must be"},
		"unknown spillover":         {"candidates: [{target: t}]}", "candidates: [{target: t, adaptive: true, spillover: nope}]}", "unknown spillover"},
		"bad breaker state":         {`base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", breaker: {state: global}}`, "local or shared"},
		"decreasing ramp":           {`base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", breaker: {ramp_steps: [50, 10]}}`, "ramp_steps"},
		"quota scope":               {`base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", limits: {window_quota: {requests: 1, window_ms: 60000, scope: global}}}`, "scope"},
		"schedule unknown stage":    {"budget_ms: 1000", "budget_ms: 1000\n    schedules: [{name: b, busy: \"09:00-18:00\", stage: nope, weights: {t: 1}}]", "no stage named"},
		"schedule bad busy":         {"budget_ms: 1000", "budget_ms: 1000\n    schedules: [{name: b, busy: \"9am-6pm\", stage: s1, weights: {t: 1}}]", "busy must be"},
		"schedule bad tz":           {"budget_ms: 1000", "budget_ms: 1000\n    schedules: [{name: b, tz: Mars/Base, busy: \"09:00-18:00\", stage: s1, weights: {t: 1}}]", "unknown tz"},
		"schedule foreign target":   {"budget_ms: 1000", "budget_ms: 1000\n    schedules: [{name: b, busy: \"09:00-18:00\", stage: s1, weights: {x: 1}}]", "not a candidate"},
		"variant unknown chain":     {"budget_ms: 1000", "budget_ms: 1000\n    variants: [{name: v, percent: 5, chain_ref: nope}]", "unknown chain_ref"},
		"variant over 100":          {"budget_ms: 1000", "budget_ms: 1000\n    variants: [{name: v, percent: 100.5, chain_ref: nope}]", "percent"},
		"pricing currency":          {"t: {provider: p, model: m}", "t: {provider: p, model: m, pricing: {input_per_mtok: 1, output_per_mtok: 2, currency: usd}}", "3-letter"},
		"negative pricing":          {"t: {provider: p, model: m}", "t: {provider: p, model: m, pricing: {input_per_mtok: -1, output_per_mtok: 2}}", "pricing must be"},
		"variant precision":         {"budget_ms: 1000", "budget_ms: 1000\n    variants: [{name: v, percent: 0.125, chain_ref: nope}]", "two decimals"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(valid, c.from, c.to, 1)
			if doc == valid {
				t.Fatalf("replacement did not apply")
			}
			_, err := Load([]byte(doc), "r", 1, "test")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestDialectExtendsAndProviderVars(t *testing.T) {
	doc := strings.Replace(valid, "dialect: openai", `dialect: azure-openai, dialect_vars: {api_version: "2030-01-01"}`, 1)
	doc += `
dialects:
  openai:
    extends: openai
    headers: {X-Org: acme}
`
	snap, err := Load([]byte(doc), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	p := snap.Providers["p"]
	if p.Dialect.Family != "openai" || p.Vars["api_version"] != "2030-01-01" || p.Dialect.Auth == nil || p.Dialect.Auth.Name != "api-key" {
		t.Fatalf("azure dialect = %+v vars = %v", p.Dialect, p.Vars)
	}
	// A release dialect named like a built-in extends the built-in.
	if d := snap.Dialects["openai"]; d == nil || d.Headers["X-Org"] != "acme" || d.Family != "openai" || d.Builtin {
		t.Fatalf("override = %+v", d)
	}
	// azure-openai extends the built-in openai, not the release override.
	if p.Dialect.Headers["X-Org"] != "" {
		t.Fatal("built-ins must not inherit release overrides")
	}
}

func TestBuiltinDialectsCompile(t *testing.T) {
	for name := range BuiltinDialects() {
		doc := strings.Replace(valid, "dialect: openai", "dialect: "+name+", dialect_vars: {project: test}", 1)
		if _, err := Load([]byte(doc), "r", 1, "test"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDialectRejections(t *testing.T) {
	cases := map[string]struct{ dialects, want string }{
		"family":        {"d: {family: soap}", "family must be"},
		"cycle":         {"d: {extends: d2}\n  d2: {extends: d}", "cycle"},
		"unknown base":  {"d: {extends: nope}", "unknown dialect"},
		"bad cel":       {`d: {extends: openai, errors: [{when: "status ==", outcome: unavailable}]}`, "condition"},
		"bad outcome":   {`d: {extends: openai, errors: [{when: "status == 1", outcome: ok}]}`, "cannot come from"},
		"missing var":   {`d: {extends: openai, endpoint: {path: "/x/{tenant}"}}`, "undefined variables [tenant]"},
		"secret header": {`d: {extends: openai, headers: {X-Api-Key: k}}`, "use auth"},
		"auth name":     {`d: {extends: openai, auth: {type: header}}`, "needs a name"},
		"cc token url":  {`d: {extends: openai, auth: {type: client_credentials}}`, "needs token_url"},
		"sa scope":      {`d: {extends: openai, auth: {type: service_account}}`, "needs a scope"},
		"token fields":  {`d: {extends: openai, auth: {type: bearer, scope: x}}`, "are for service_account"},
		"client auth":   {`d: {extends: openai, auth: {type: client_credentials, token_url: "https://t", client_auth: jwt}}`, "client_auth is body or basic"},
		"token scheme":  {`d: {extends: openai, auth: {type: client_credentials, token_url: "ftp://t"}}`, "http(s) URL"},
		"sigv4 scope":   {`d: {extends: openai, auth: {type: sigv4, service: bedrock}}`, "needs service and region"},
		"sigv4 name":    {`d: {extends: openai, auth: {type: sigv4, service: s, region: r, name: X-Key}}`, "no name or prefix"},
		"region misuse": {`d: {extends: openai, auth: {type: bearer, region: r}}`, "are for auth sigv4"},
		"sigv4 var":     {`d: {extends: openai, auth: {type: sigv4, service: s, region: "{zone}"}}`, "undefined variables [zone]"},
		"stream format": {`d: {extends: openai, stream: {format: jsonseq}}`, "sse, ndjson or aws_eventstream"},
		"stream paths":  {`d: {extends: openai, stream: {text: "$.t"}}`, "are for the generic_json family"},
		"stream text":   {`d: {family: generic_json, endpoint: {path: /g}, response: {text: "$.t"}, stream: {done_when: "event.done"}}`, "needs stream.text"},
		"stream path":   {`d: {family: generic_json, endpoint: {path: /g, stream_path: /s}, response: {text: "$.t"}}`, "streams only with stream.text"},
		"done when":     {`d: {family: generic_json, endpoint: {path: /g}, response: {text: "$.t"}, stream: {text: "$.t", done_when: "event.done +"}}`, "stream.done_when"},
		"bad op":        {`d: {extends: openai, request: [{op: set, path: "$.a"}]}`, "value is required"},
		"embed format":  {`d: {extends: openai, endpoint: {embeddings_format: predict}}`, "are for the gemini family"},
		"embed value":   {`d: {extends: gemini, endpoint: {embeddings_format: rest}}`, "batch_embed or predict"},
		"cache var":     {`d: {extends: gemini, endpoint: {cache_model: "projects/{project}/models/{model}"}}`, "undefined variables [project]"},
		"bad path":      {`d: {extends: openai, response: {usage: {input: "usage.in"}}}`, "must start with $"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(valid, "dialect: openai", "dialect: d", 1) + "dialects:\n  " + c.dialects + "\n"
			_, err := Load([]byte(doc), "r", 1, "test")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
	doc := strings.Replace(valid, "dialect: openai", "dialect: nope", 1)
	if _, err := Load([]byte(doc), "r", 1, "test"); err == nil || !strings.Contains(err.Error(), "unknown dialect") {
		t.Fatalf("unknown provider dialect: %v", err)
	}
}

func TestPreprocessRejections(t *testing.T) {
	const pre = `
object_stores:
  st: {kind: s3, endpoint: "https://s3.example.com", bucket: b, access_key: {ref: "env://A"}, secret_key: {ref: "env://S"}}
preprocessors:
  m:
    kind: media
    store: st
    backends: [{name: local}, {name: svc, kind: remote, url: "https://prep.example.com/v1", weight: 0}]
    overflow: [{from: local, when: [admission_full], to: svc}]
  r:
    kind: media
    backends: [{name: svc, kind: remote, url: "https://prep.example.com/v1"}]
`
	base := strings.Replace(valid, "t: {provider: p, model: m}", "t: {provider: p, model: m, preprocess: {pipeline: m, output: signed_https}}\n  u: {provider: p, model: m, preprocess: {pipeline: r, output: object_uri}}", 1) + pre
	snap, err := Load([]byte(base), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	tp := snap.Targets["t"].Preprocess
	if tp.Timeout != 10*1e9 || tp.OnFailure != OnFailureSkip || tp.Pipeline.MaxAsset != 50<<20 || len(tp.Pipeline.Weights) != 2 || tp.Pipeline.Weights[1] != 0 {
		t.Fatalf("defaults not applied: %+v %+v", tp, tp.Pipeline)
	}
	cases := map[string]struct{ from, to, want string }{
		"unknown pipeline":   {"pipeline: m, output: signed", "pipeline: nope, output: signed", "unknown pipeline"},
		"bad output":         {"output: signed_https", "output: gcs", "output must be"},
		"needs store":        {"    store: st\n", "", "needs a store"},
		"unknown store":      {"store: st", "store: nope", "unknown store"},
		"bad condition":      {"when: [admission_full]", "when: [http_418]", "when must be"},
		"remote admission":   {"{from: local, when: [admission_full], to: svc}", "{from: svc, when: [admission_full], to: local}", "applies to local"},
		"local 429":          {"when: [admission_full]", "when: [http_429]", "applies to remote"},
		"overflow to self":   {"to: svc}]", "to: local}]", "two different backends"},
		"all zero weights":   {"[{name: local}, {name: svc", "[{name: local, weight: 0}, {name: svc", "must not all be zero"},
		"remote without url": {`[{name: svc, kind: remote, url: "https://prep.example.com/v1"}]`, `[{name: svc, kind: remote}]`, "need an http(s) url"},
		"local with url":     {"[{name: local}", `[{name: local, url: "https://x.example.com"}`, "apply to remote"},
		"store endpoint":     {`endpoint: "https://s3.example.com"`, `endpoint: "https://s3.example.com/path"`, "endpoint must be"},
		"bad on_failure":     {"output: signed_https}", "output: signed_https, on_failure: retry}", "on_failure must be"},
		"bad timeout":        {"output: signed_https}", "output: signed_https, timeout_ms: 5}", "timeout_ms"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(base, c.from, c.to, 1)
			if doc == base {
				t.Fatalf("replacement did not apply")
			}
			_, err := Load([]byte(doc), "r", 1, "test")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestPluginConfig(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	base := strings.Replace(valid, "providers:\n  p: {dialect: openai,", "providers:\n  p: {dialect: signed,", 1) + `
plugins:
  sig: {sha256: "` + sha + `"}
dialects:
  base-signed: {extends: openai, plugin: sig}
  signed: {extends: base-signed, auth: {type: none}}
`
	snap, err := Load([]byte(base), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	p := snap.Providers["p"].Dialect.Plugin
	if p == nil || p.SHA256 != sha || p.Memory != 32 || p.Timeout.Milliseconds() != 200 {
		t.Fatalf("plugin not inherited through extends or defaults missing: %+v", p)
	}
	cases := map[string]struct{ from, to, want string }{
		"unknown plugin": {"plugin: sig}", "plugin: nope}", "unknown plugin"},
		"bad sha":        {`sha256: "` + sha + `"`, `sha256: "abc"`, "64 hex"},
		"http url":       {`sha256: "` + sha + `"}`, `sha256: "` + sha + `", url: "http://x.example.com/p.wasm"}`, "https:// or file://"},
		"memory":         {`sha256: "` + sha + `"}`, `sha256: "` + sha + `", memory_mib: 4096}`, "memory_mib"},
		"timeout":        {`sha256: "` + sha + `"}`, `sha256: "` + sha + `", timeout_ms: 60000}`, "timeout_ms"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(base, c.from, c.to, 1)
			if doc == base {
				t.Fatalf("replacement did not apply")
			}
			_, err := Load([]byte(doc), "r", 1, "test")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestKeyAutoDisableConfig(t *testing.T) {
	snap, err := Load([]byte(valid), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if k := snap.Providers["p"].KeyAutoDisable; k.Off || k.Failures != 5 || k.Window != 10*time.Minute {
		t.Fatalf("defaults = %+v", k)
	}
	with := func(v string) string {
		return strings.Replace(valid, `base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", key_auto_disable: `+v+`}`, 1)
	}
	snap, err = Load([]byte(with("{failures: 2, window_ms: 60000}")), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if k := snap.Providers["p"].KeyAutoDisable; k.Failures != 2 || k.Window != time.Minute {
		t.Fatalf("set = %+v", k)
	}
	for _, bad := range []string{"{failures: -1}", "{failures: 1001}", "{window_ms: 10}"} {
		if _, err := Load([]byte(with(bad)), "r", 1, "test"); err == nil || !strings.Contains(err.Error(), "key_auto_disable") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestShadowCompareConfig(t *testing.T) {
	base := strings.Replace(valid, "    budget_ms: 1000\n", "    budget_ms: 1000\n    shadow: [{name: r, target: t, percent: 10, compare: COMPARE}]\n", 1)
	base = strings.Replace(base, "  t: {provider: p, model: m}\n", "  t: {provider: p, model: m}\n  e: {provider: p, model: em, capabilities: {embedding: true}}\n", 1)
	snap, err := Load([]byte(strings.Replace(base, "COMPARE", `{fields: ["$.a", "$.b[*]"], similarity: {target: e}}`, 1)), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	r := snap.Scenes["s"].Shadow[0]
	if !r.Compares() || len(r.Fields) != 2 || r.Similarity.Target.Name != "e" || r.Similarity.MaxChars != 8000 || r.Similarity.Timeout != 10*time.Second {
		t.Fatalf("compiled = %+v %+v", r, r.Similarity)
	}
	for c, want := range map[string]string{
		`{}`:                                      "needs fields or similarity",
		`{fields: ["a"]}`:                         "must start with $",
		`{fields: ["$.a", "$.a"]}`:                "listed twice",
		`{similarity: {target: t}}`:               "not an embedding model",
		`{similarity: {target: nope}}`:            "unknown target",
		`{similarity: {target: e, max_chars: 5}}`: "max_chars",
	} {
		if _, err := Load([]byte(strings.Replace(base, "COMPARE", c, 1)), "r", 1, "test"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", c, err, want)
		}
	}
}

func TestOutputSchemaConfig(t *testing.T) {
	doc := strings.Replace(valid, "budget_ms: 1000", "budget_ms: 1000\n    output: {schema: enforce, max_errors: 5}", 1)
	snap, err := Load([]byte(doc), "r1", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if sc := snap.Scenes["s"]; sc.SchemaMode != "enforce" || sc.SchemaMaxErrors != 5 {
		t.Fatalf("scene = %s %d", sc.SchemaMode, sc.SchemaMaxErrors)
	}
	if !snap.Scenes["s"].Chain[0].EnterOn["schema_mismatch"] {
		t.Fatal("schema_mismatch is not in the default enter_on")
	}
	if snap, _ = Load([]byte(valid), "r1", 1, "test"); snap.Scenes["s"].SchemaMode != "off" {
		t.Fatal("default mode is not off")
	}
	lowering := `
dialects:
  low:
    extends: %s
    schema_lowering: %s
`
	cases := map[string]struct{ output, family, lowering, want string }{
		"bad mode":       {"{schema: strict}", "", "", "output.schema must be"},
		"max errors":     {"{schema: observe, max_errors: 50}", "", "", "max_errors"},
		"bad op":         {"", "openai", "{ops: [compress]}", "unknown op"},
		"drop type":      {"", "openai", "{drop_keywords: [type]}", "cannot remove"},
		"field openai":   {"", "openai", "{field: responseSchema}", "field is for the gemini family"},
		"bad field":      {"", "gemini", "{field: schema}", "field must be"},
		"anthropic":      {"", "anthropic", "{ops: [drop_unique_items]}", "openai and gemini families"},
		"gemini lowered": {"", "gemini", "{field: responseSchema, ops: [nullable_union]}", ""},
	}
	for name, c := range cases {
		d := valid
		if c.output != "" {
			d = strings.Replace(d, "budget_ms: 1000", "budget_ms: 1000\n    output: "+c.output, 1)
		}
		if c.family != "" {
			d = strings.Replace(d, "dialect: openai", "dialect: low", 1) + fmt.Sprintf(lowering, c.family, c.lowering)
		}
		_, err := Load([]byte(d), "r1", 1, "test")
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestTimingAndBreakerScopeConfig(t *testing.T) {
	const doc = `
schema_version: 1
providers:
  p: {dialect: openai, base_url: "https://up.example.com/v1", breaker: {scope: target_scene, count_on: [unavailable]}}
targets:
  t: {provider: p, model: m}
  u: {provider: p, model: m2}
scenes:
  s:
    budget_ms: 1000
    max_peer_hops: 1
    chain:
      - {name: s1, candidates: [{target: t, fallback: {max_elapsed_ms: 300}}]}
      - {name: s2, enter_on: ["elapsed<300"], candidates: [{target: u}]}
      - {name: s3, enter_on: [timeout, "elapsed >= 300"], candidates: [{target: u}]}
      - {name: s4, enter_on: [], candidates: [{target: u}]}
`
	snap, err := Load([]byte(doc), "r1", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	ch := snap.Scenes["s"].Chain
	if ch[1].EnterBelow.Milliseconds() != 300 || !ch[1].EnterOn["unavailable"] || !ch[1].EnterOn["schema_mismatch"] {
		t.Fatalf("elapsed-only enter_on: %+v", ch[1].EnterOn)
	}
	if ch[2].EnterAtLeast.Milliseconds() != 300 || ch[2].EnterOn["unavailable"] || !ch[2].EnterOn["timeout"] {
		t.Fatalf("mixed enter_on: %+v %v", ch[2].EnterOn, ch[2].EnterAtLeast)
	}
	if len(ch[3].EnterOn) != 0 {
		t.Fatalf("empty enter_on now enters on %v", ch[3].EnterOn)
	}
	tg := snap.Targets["t"]
	if tg.BreakerKey("s") != "t|s" || !tg.Provider.Breaker.Counts("unavailable") || tg.Provider.Breaker.Counts("connect_failed") {
		t.Fatalf("breaker: key %s counts %v", tg.BreakerKey("s"), tg.Provider.Breaker.CountOn)
	}

	cases := map[string][2]string{
		"bad elapsed":    {`enter_on: ["elapsed<300"]`, `enter_on: ["elapsed<=300"]`},
		"zero elapsed":   {`enter_on: ["elapsed<300"]`, `enter_on: ["elapsed<0"]`},
		"twice":          {`enter_on: ["elapsed<300"]`, `enter_on: ["elapsed<300", "elapsed<200"]`},
		"empty range":    {`enter_on: ["elapsed<300"]`, `enter_on: ["elapsed<300", "elapsed>=400"]`},
		"max elapsed":    {"max_elapsed_ms: 300", "max_elapsed_ms: 0"},
		"hops":           {"max_peer_hops: 1", "max_peer_hops: -1"},
		"scope":          {"scope: target_scene", "scope: scene"},
		"count_on class": {"count_on: [unavailable]", "count_on: [content_filtered]"},
		"count_on empty": {"count_on: [unavailable]", "count_on: []"},
	}
	for name, c := range cases {
		if _, err := Load([]byte(strings.Replace(doc, c[0], c[1], 1)), "r1", 1, "test"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMediaPrecheckConfig(t *testing.T) {
	const doc = `
schema_version: 1
object_stores:
  st: {kind: s3, endpoint: "https://s3.example.com", bucket: b, public_base_url: "https://cdn.example.com/m",
       access_key: {ref: "env://A"}, secret_key: {ref: "env://S"}}
preprocessors:
  m:
    kind: media
    store: st
    limits: {probe_size: range, rehost_hosts: [Media.Example.com], on_unlisted: reject, max_timeout_ms: {public_https: 2000}}
    backends: [{name: local}]
  g:
    kind: media
    backends: [{name: local}]
providers:
  p: {dialect: openai, base_url: "https://up.example.com/v1"}
targets:
  t: {provider: p, model: m, preprocess: {pipeline: m, output: public_https, timeout_ms: 5000}}
  u: {provider: p, model: m2, preprocess: {pipeline: g, output: inline_base64, on_failure: original_refs, original_refs_hosts: [cdn.example.com]}}
scenes:
  s:
    budget_ms: 1000
    chain: [{name: s1, candidates: [{target: t}, {target: u}]}]
`
	snap, err := Load([]byte(doc), "r1", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	tp := snap.Targets["t"].Preprocess
	if tp.Timeout != 2*time.Second || !tp.Pipeline.Probe || !tp.Pipeline.Rehost["media.example.com"] || !tp.Pipeline.RejectUnlisted {
		t.Fatalf("media limits: timeout %v %+v", tp.Timeout, tp.Pipeline)
	}
	if up := snap.Targets["u"].Preprocess; !up.OriginalHosts["cdn.example.com"] || len(up.OriginalHosts) != 1 {
		t.Fatalf("original_refs_hosts: %v", up.OriginalHosts)
	}
	cases := map[string]struct{ from, to, want string }{
		"probe_size":         {"probe_size: range", "probe_size: head", "probe_size must be range"},
		"rehost glob":        {"rehost_hosts: [Media.Example.com]", "rehost_hosts: ['*.example.com']", "exact host names"},
		"rehost port":        {"rehost_hosts: [Media.Example.com]", "rehost_hosts: ['media.example.com:443']", "exact host names"},
		"on_unlisted":        {"on_unlisted: reject", "on_unlisted: drop", "on_unlisted must be"},
		"on_unlisted alone":  {"rehost_hosts: [Media.Example.com], ", "", "on_unlisted needs rehost_hosts"},
		"timeout output":     {"max_timeout_ms: {public_https: 2000}", "max_timeout_ms: {gcs: 2000}", "unknown output"},
		"timeout range":      {"max_timeout_ms: {public_https: 2000}", "max_timeout_ms: {public_https: 50}", "within [100, 600000]"},
		"public needs base":  {`, public_base_url: "https://cdn.example.com/m"`, "", "needs public_base_url"},
		"public base scheme": {`public_base_url: "https://cdn.example.com/m"`, `public_base_url: "http://cdn.example.com/m"`, "public_base_url must be"},
		"public base query":  {`public_base_url: "https://cdn.example.com/m"`, `public_base_url: "https://cdn.example.com/m?x=1"`, "public_base_url must be"},
		"orig hosts alone":   {"on_failure: original_refs, ", "", "needs on_failure: original_refs"},
		"orig hosts glob":    {"original_refs_hosts: [cdn.example.com]", "original_refs_hosts: ['cdn.*']", "exact host names"},
		"text limits":        {"  g:\n    kind: media\n", "  g:\n    kind: media\n  x:\n    kind: text\n    limits: {probe_size: range}\n", "only apply to media"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			d := strings.Replace(doc, c.from, c.to, 1)
			if d == doc {
				t.Fatalf("replacement did not apply")
			}
			_, err := Load([]byte(d), "r1", 1, "test")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestIntegrityAndPricingConfig(t *testing.T) {
	const doc = `
schema_version: 1
dialects:
  d:
    extends: openai
    response: {usage: {input: "$.u.in", output: "$.u.out", cached_input: "$.u.cached"}}
    integrity: [{name: fingerprint, when: "response.headers['x-backend'] == 'stub'", outcome: unavailable}]
providers:
  p: {dialect: d, base_url: "https://up.example.com/v1"}
targets:
  t: {provider: p, model: m, pricing: {input_per_mtok: 2, output_per_mtok: 8, cached_input_per_mtok: 0.5}}
scenes:
  s:
    budget_ms: 1000
    integrity:
      - {name: media_ingestion, when: "features.images > 0 && usage.input < features.images * 200"}
    chain: [{name: s1, candidates: [{target: t}]}]
`
	snap, err := Load([]byte(doc), "r1", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if ir := snap.Scenes["s"].Integrity; len(ir) != 1 || ir[0].Class != "invalid_output" || ir[0].Detail != "media_ingestion" {
		t.Fatalf("scene integrity %+v", ir)
	}
	d := snap.Targets["t"].Provider.Dialect
	if len(d.Integrity) != 1 || d.Integrity[0].Class != "unavailable" || d.UsageCached == nil {
		t.Fatalf("dialect %+v", d.Integrity)
	}
	pr := snap.Targets["t"].Spec.Pricing
	if pr.Currency != "USD" || pr.PriceOf("input") != 2 || pr.PriceOf("output") != 8 || pr.PriceOf("cached_input") != -1.5 || pr.PriceOf("cache_write") != 0 {
		t.Fatalf("pricing %+v", pr)
	}
	cases := map[string][2]string{
		"bad cel":        {"usage.input < features.images * 200", "usage.input < "},
		"not bool":       {`"features.images > 0 && usage.input < features.images * 200"`, `"usage.input"`},
		"unknown var":    {"usage.input < features.images * 200", "usage.input < body.size"},
		"bad outcome":    {"outcome: unavailable", "outcome: timeout"},
		"bad name":       {"name: media_ingestion", "name: Media-Ingestion"},
		"duplicate name": {`- {name: media_ingestion, when: "features.images > 0 && usage.input < features.images * 200"}`, `- {name: a, when: "true"}` + "\n      - {name: a, when: \"false\"}"},
		"cached price":   {"cached_input_per_mtok: 0.5", "cached_input_per_mtok: -1"},
		"usage path":     {`cached_input: "$.u.cached"`, `cached_input: "u.cached["`},
	}
	for name, c := range cases {
		d := strings.Replace(doc, c[0], c[1], 1)
		if d == doc {
			t.Errorf("%s: replacement did not apply", name)
			continue
		}
		if _, err := Load([]byte(d), "r1", 1, "test"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCompatConfig(t *testing.T) {
	const doc = `
schema_version: 1
dialects:
  d:
    extends: openai
    priority: {header: X-Tier, values: {batch: flex}, traffic_header: X-Traffic}
providers:
  p: {dialect: d, base_url: "https://up.example.com/v1", key_base_url_hosts: ["eu.example.com", "10.0.0.1:8443"], priority_values: {critical: priority}}
  q: {dialect: openai, base_url: "https://up.example.com/v1"}
  g: {dialect: gemini, base_url: "https://up.example.com/v1beta"}
targets:
  t: {provider: p, model: m, priority_values: {batch: dedicated}}
  u: {provider: q, model: m}
  w: {provider: g, model: m}
scenes:
  s:
    budget_ms: 1000
    max_priority: critical
    response: {model: logical}
    chain: [{name: s1, candidates: [{target: t}]}]
`
	snap, err := Load([]byte(doc), "r1", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	s := snap.Scenes["s"]
	if !s.LogicalModel || s.MaxPriority != "critical" {
		t.Fatalf("scene %+v", s)
	}
	tg := snap.Targets["t"]
	if tg.TierValue("batch") != "dedicated" || tg.TierValue("critical") != "priority" || tg.TierValue("standard") != "" {
		t.Fatalf("tiers %q %q", tg.TierValue("batch"), tg.TierValue("critical"))
	}
	if p := snap.Targets["u"].Provider.Dialect.Priority; p == nil || p.Field == nil || p.TrafficField == nil {
		t.Fatalf("built-in openai priority %+v", p)
	}
	cases := map[string][2]string{
		"response model":   {"model: logical", "model: alias"},
		"max priority":     {"max_priority: critical", "max_priority: urgent"},
		"level":            {"values: {batch: flex}", "values: {slow: flex}"},
		"tier value":       {"values: {batch: flex}", `values: {batch: "a b"}`},
		"header and field": {"header: X-Tier,", `header: X-Tier, field: "$.tier",`},
		"sensitive header": {"header: X-Tier,", "header: Authorization,"},
		"values nowhere":   {"header: X-Tier, ", ""},
		"host":             {`"eu.example.com"`, `"https://eu.example.com"`},
		"target values":    {"w: {provider: g, model: m}", "w: {provider: g, model: m, priority_values: {batch: x}}"},
	}
	for name, c := range cases {
		d := strings.Replace(doc, c[0], c[1], 1)
		if d == doc {
			t.Errorf("%s: replacement did not apply", name)
			continue
		}
		if _, err := Load([]byte(d), "r1", 1, "test"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
