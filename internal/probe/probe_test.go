package probe

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const doc = `
schema_version: 1
providers:
  good: {dialect: openai, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_PROBE_KEY"}], status: testing}
  wrap: {dialect: openai, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_PROBE_KEY"}], status: testing}
  strict: {dialect: openai-compatible-strict, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_PROBE_KEY"}], status: testing}
targets:
  good-m: {provider: good, model: m-good}
  wrap-m: {provider: wrap, model: m-wrap}
  strict-m: {provider: strict, model: m-wrap}
  emb-m: {provider: good, model: m-emb, capabilities: {embedding: true}}
  vis-m: {provider: good, model: m-vis, capabilities: {modalities: [text, image]}, native: {reasoning_effort: [], seed: [], custom_knob: [], verbosity: [low, high]}}
scenes:
  s:
    budget_ms: 3000
    chain: [{name: a, candidates: [{target: good-m}]}]
`

func setup(t *testing.T) (*config.Snapshot, *mockupstream.Server) {
	t.Setenv("ZR_PROBE_KEY", "sk-probe-good")
	mock := mockupstream.New()
	ms := httptest.NewServer(mock.Handler())
	t.Cleanup(ms.Close)
	snap, err := config.Load([]byte(strings.ReplaceAll(doc, "{{MOCK}}", ms.URL)), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	return snap, mock
}

func results(r Report) map[Item]Result {
	m := map[Item]Result{}
	for _, x := range r.Results {
		m[x.Item] = x
	}
	return m
}

func TestProbeWellBehavedUpstream(t *testing.T) {
	snap, mock := setup(t)
	mock.Set("m-good", mockupstream.Behavior{Keys: []string{"sk-probe-good"}})
	p := &Prober{Client: dialect.NewClient(), Keys: credential.NewPools(), Samples: 5}
	rep := p.Run(context.Background(), snap.Targets["good-m"], AllItems, "r")
	if !rep.Pass {
		t.Fatalf("report = %+v", rep.Results)
	}
	if rep.P50MS < 0 || rep.P95MS < rep.P50MS || len(rep.Results) != len(AllItems) {
		t.Fatalf("latency %d/%d results %d", rep.P50MS, rep.P95MS, len(rep.Results))
	}
	// auth sent the wrong key once.
	if !strings.Contains(strings.Join(mock.Auths("m-good"), ","), badKey) {
		t.Fatal("wrong-key check did not run")
	}
}

func TestProbeCatchesMisbehaviour(t *testing.T) {
	snap, mock := setup(t)
	// A relay that answers every error with HTTP 200.
	mock.Set("m-wrap", mockupstream.Behavior{Keys: []string{"sk-probe-good"}, WrapErrors: true})
	p := &Prober{Client: dialect.NewClient(), Keys: credential.NewPools()}
	rep := p.Run(context.Background(), snap.Targets["wrap-m"], []Item{Auth, Invalid}, "r")
	res := results(rep)
	if rep.Pass || res[Auth].Pass || res[Invalid].Pass {
		t.Fatalf("wrapped errors must fail auth and invalid: %+v", rep.Results)
	}
	if got := rep.Failed(); len(got) != 2 {
		t.Fatalf("failed = %v", got)
	}
	// The strict dialect unwraps them: the same relay now passes.
	rep = p.Run(context.Background(), snap.Targets["strict-m"], []Item{Auth, Invalid}, "r")
	if !rep.Pass {
		t.Fatalf("strict dialect: %+v", rep.Results)
	}
}

// Embedding models get the embedding check; chat-only items skip.
func TestProbeEmbeddingModel(t *testing.T) {
	snap, mock := setup(t)
	mock.Set("m-emb", mockupstream.Behavior{Keys: []string{"sk-probe-good"}})
	p := &Prober{Client: dialect.NewClient(), Keys: credential.NewPools()}
	rep := p.Run(context.Background(), snap.Targets["emb-m"], nil, "r")
	res := results(rep)
	if !rep.Pass || !res[Auth].Pass || !res[Embed].Pass || !res[Latency].Pass || !res[Stream].Skipped || !res[JSON].Skipped {
		t.Fatalf("report = %+v", rep.Results)
	}
	if res[Embed].Detail != "" {
		t.Fatalf("embed detail = %q", res[Embed].Detail)
	}
	if !strings.Contains(mock.LastURL("m-emb"), "/embeddings") {
		t.Fatalf("url = %s", mock.LastURL("m-emb"))
	}
}

func TestParseItems(t *testing.T) {
	if its, err := ParseItems("auth, chat"); err != nil || len(its) != 2 {
		t.Fatal(its, err)
	}
	if _, err := ParseItems("auth,nope"); err == nil {
		t.Fatal("unknown item accepted")
	}
}

func TestProbeImageAndNative(t *testing.T) {
	snap, mock := setup(t)
	p := &Prober{Client: dialect.NewClient(), Keys: credential.NewPools()}
	rep := p.Run(context.Background(), snap.Targets["vis-m"], []Item{Image, Native}, "r")
	res := results(rep)
	if !rep.Pass || !res[Image].Pass || !res[Native].Pass ||
		res[Native].Detail != "custom_knob: no sample value, not checked" {
		t.Fatalf("report = %+v", rep.Results)
	}
	if !strings.Contains(string(mock.LastBody("m-vis")), `"verbosity":"low"`) {
		t.Fatalf("whitelisted value not used: %s", mock.LastBody("m-vis"))
	}

	mock.Set("m-vis", mockupstream.Behavior{NoImages: true, RejectFields: []string{"seed", "verbosity"}})
	rep = p.Run(context.Background(), snap.Targets["vis-m"], []Item{Image, Native}, "r")
	res = results(rep)
	if rep.Pass || res[Image].Pass || res[Native].Pass || strings.Join(res[Native].FailedKeys, ",") != "seed,verbosity" {
		t.Fatalf("report = %+v", rep.Results)
	}

	// Text-only targets skip the image item; no whitelist skips native.
	rep = p.Run(context.Background(), snap.Targets["good-m"], []Item{Image, Native}, "r")
	if res := results(rep); !res[Image].Skipped || !res[Native].Skipped || !rep.Pass {
		t.Fatalf("report = %+v", rep.Results)
	}
}
