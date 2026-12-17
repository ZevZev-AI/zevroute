package release

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/instance"
	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/plugin"
	"github.com/ZevZev-AI/zevroute/internal/secrets"
	"github.com/ZevZev-AI/zevroute/internal/store"
)

const prefix = "/zevroute/v1"

const docA = `
schema_version: 1
providers:
  p: {dialect: openai, base_url: "http://u/v1"}
targets:
  a: {provider: p, model: m-a}
  b: {provider: p, model: m-b}
scenes:
  s:
    budget_ms: 3000
    chain:
      - {name: one, candidates: [{target: a}, {target: b}]}
`

var docB = strings.Replace(docA, "budget_ms: 3000", "budget_ms: 4000", 1)

func manager() (*Manager, *kv.Mem) {
	mem := kv.NewMem()
	return &Manager{Store: mem, Prefix: prefix}, mem
}

func TestPublishRollbackAndAudit(t *testing.T) {
	ctx := context.Background()
	m, mem := manager()
	if _, err := m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(docA), By: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(docB)}); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("re-publishing an id: %v", err)
	}
	if _, err := m.Publish(ctx, PublishInput{Release: "bad id", Document: []byte(docB)}); err == nil {
		t.Fatal("invalid id accepted")
	}
	if _, err := m.Publish(ctx, PublishInput{Release: "r-bad", Document: []byte("schema_version: 1\nproviders: {}\nbogus: 1\n")}); err == nil {
		t.Fatal("invalid document accepted")
	}
	a, err := m.Publish(ctx, PublishInput{Release: "r2", Document: []byte(docB), By: "bob", Note: "more budget"})
	if err != nil || a.Previous != "r1" {
		t.Fatalf("publish r2: %+v %v", a, err)
	}

	// Rollback defaults to the previous release, and can be undone.
	a, err = m.Rollback(ctx, "", "carol", "regression")
	if err != nil || a.Release != "r1" || a.Previous != "r2" {
		t.Fatalf("rollback: %+v %v", a, err)
	}
	a, err = m.Rollback(ctx, "", "carol", "")
	if err != nil || a.Release != "r2" {
		t.Fatalf("roll forward: %+v %v", a, err)
	}
	if _, err := m.Rollback(ctx, "r2", "", ""); err == nil {
		t.Fatal("rollback to the active release must fail")
	}
	if _, err := m.Rollback(ctx, "r9", "", ""); err == nil {
		t.Fatal("rollback to a missing release must fail")
	}

	hist, err := m.History(ctx)
	if err != nil || len(hist) != 2 || hist[0].ID != "r2" || !hist[0].Active || hist[0].By != "bob" || hist[1].ID != "r1" {
		t.Fatalf("history = %+v %v", hist, err)
	}
	recs, _ := m.Audit(ctx, 0)
	var actions []string
	for _, r := range recs {
		actions = append(actions, r.Action+":"+r.Release)
	}
	if got := strings.Join(actions, " "); got != "rollback:r2 rollback:r1 publish:r2 publish:r1" {
		t.Fatalf("audit = %s", got)
	}

	// The data plane's view of the pointer.
	raw, _, _ := mem.Get(ctx, prefix+store.ActiveKey)
	var act store.Active
	_ = json.Unmarshal(raw, &act)
	if act.Release != "r2" {
		t.Fatalf("active = %+v", act)
	}
}

// racing injects a concurrent write right after the active pointer is read.
type racing struct {
	*kv.Mem
	once func()
}

func (r *racing) GetEntry(ctx context.Context, key string) (kv.Entry, bool, error) {
	e, ok, err := r.Mem.GetEntry(ctx, key)
	if strings.HasSuffix(key, store.ActiveKey) && r.once != nil {
		f := r.once
		r.once = nil
		f()
	}
	return e, ok, err
}

func TestPublishConflictIsDetected(t *testing.T) {
	ctx := context.Background()
	mem := kv.NewMem()
	r := &racing{Mem: mem}
	m := &Manager{Store: r, Prefix: prefix}
	if _, err := m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(docA)}); err != nil {
		t.Fatal(err)
	}
	other := &Manager{Store: mem, Prefix: prefix}
	r.once = func() {
		if _, err := other.Publish(ctx, PublishInput{Release: "r-other", Document: []byte(docA)}); err != nil {
			t.Error(err)
		}
	}
	if _, err := m.Publish(ctx, PublishInput{Release: "r2", Document: []byte(docB)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want conflict", err)
	}
	if _, ok, _ := mem.Get(ctx, prefix+store.ReleasesPrefix+"r2"); ok {
		t.Fatal("a conflicting publish must not store its release")
	}
	cur, _, _ := other.Current(ctx)
	if cur.Release != "r-other" {
		t.Fatalf("active = %s", cur.Release)
	}
	// Same for rollback.
	r.once = func() { _, _ = other.Rollback(ctx, "", "", "") }
	if _, err := m.Rollback(ctx, "r1", "", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("rollback err = %v, want conflict", err)
	}
}

func TestPublishGates(t *testing.T) {
	ctx := context.Background()
	m, mem := manager()
	withSecret := strings.Replace(docA, `base_url: "http://u/v1"}`, `base_url: "http://u/v1", credentials: [{ref: "secret://k1"}]}`, 1)
	if _, err := m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(withSecret)}); err == nil || !strings.Contains(err.Error(), "k1") {
		t.Fatalf("missing secret: %v", err)
	}
	kp, _ := secrets.GenerateKeyPair(time.Now())
	_ = secrets.Init(ctx, mem, prefix, kp, time.Now())
	_, _ = secrets.Put(ctx, mem, prefix, "k1", "value-0001", "u", time.Now())
	if _, err := m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(withSecret)}); err != nil {
		t.Fatal(err)
	}

	// An instance that cannot load the schema blocks the publish.
	old, _ := json.Marshal(instance.Info{ID: "old-1", Version: "v0.1", SchemaVersions: []int{0}})
	_ = mem.Put(ctx, prefix+instance.Prefix+"old-1", old)
	if _, err := m.Publish(ctx, PublishInput{Release: "r2", Document: []byte(docB)}); err == nil || !strings.Contains(err.Error(), "old-1") {
		t.Fatalf("instance gate: %v", err)
	}
	if _, err := m.Publish(ctx, PublishInput{Release: "r2", Document: []byte(docB), SkipInstanceCheck: true}); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchesAreCheckedAndAudited(t *testing.T) {
	ctx := context.Background()
	m, _ := manager()
	_, _ = m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(docA)})
	now := time.Now()
	exp := now.Add(time.Hour)
	bad := ops.Switch{ID: "x", Type: DisableTargetType, Target: "nope", Reason: "r", CreatedAt: now, ExpiresAt: &exp}
	if err := m.SetSwitch(ctx, bad, false); err == nil || !strings.Contains(err.Error(), "unknown target") {
		t.Fatalf("unknown target: %v", err)
	}
	if err := m.SetSwitch(ctx, bad, true); err != nil {
		t.Fatal(err)
	}
	pause := ops.Switch{ID: "p", Type: ops.PauseStage, Scene: "s", Stage: "zzz", Reason: "r", CreatedAt: now, ExpiresAt: &exp}
	if err := m.SetSwitch(ctx, pause, false); err == nil || !strings.Contains(err.Error(), "no stage") {
		t.Fatalf("unknown stage: %v", err)
	}
	if err := m.DeleteSwitch(ctx, "x", "bob", "done"); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteSwitch(ctx, "x", "bob", ""); err == nil {
		t.Fatal("deleting twice must fail")
	}
	recs, _ := m.Audit(ctx, 2)
	if len(recs) != 2 || recs[0].Action != "switch.delete" || recs[0].Switch == nil || recs[1].Action != "switch.set" {
		t.Fatalf("audit = %+v", recs)
	}
}

const DisableTargetType = ops.DisableTarget

func TestStatusConvergence(t *testing.T) {
	ctx := context.Background()
	m, mem := manager()
	_, _ = m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(docA)})
	for _, i := range []instance.Info{{ID: "a", Release: "r1", SchemaVersions: []int{1}}, {ID: "b", Release: "r0", SchemaVersions: []int{1}}} {
		data, _ := json.Marshal(i)
		_ = mem.PutTTL(ctx, prefix+instance.Prefix+i.ID, data, time.Minute)
	}
	st, err := m.Status(ctx)
	if err != nil || st.Converged != 1 || len(st.Instances) != 2 || st.Active.Release != "r1" {
		t.Fatalf("status = %+v %v", st, err)
	}
	mem.Expire(time.Now().Add(2 * time.Minute)) // heartbeats lapse
	st, _ = m.Status(ctx)
	if len(st.Instances) != 0 {
		t.Fatal("expired instances still listed")
	}
}

func TestAuditIsTrimmed(t *testing.T) {
	ctx := context.Background()
	m, _ := manager()
	for i := 0; i < KeepAudit+5; i++ {
		if err := m.audit(ctx, Record{At: time.Now(), Action: "switch.delete", SwitchID: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	recs, _ := m.Audit(ctx, 0)
	if len(recs) != KeepAudit {
		t.Fatalf("kept %d records", len(recs))
	}
}

func TestDiff(t *testing.T) {
	a := []byte(docA)
	b := []byte(strings.NewReplacer(
		"budget_ms: 3000", "budget_ms: 4000",
		"{target: a}, {target: b}", "{target: b}, {target: a, weight: 3}",
	).Replace(docA) + "  t:\n    budget_ms: 1000\n    chain: [{name: x, candidates: [{target: a}]}]\n")
	changes, err := Diff(a, b)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range changes {
		got[c.Path] = c.Kind + " " + c.From + "->" + c.To
	}
	want := map[string]string{
		"scenes.s.budget_ms":                                   "changed 3000->4000",
		"scenes.s.chain[name=one].candidates#order":            `changed ["a","b"]->["b","a"]`,
		"scenes.s.chain[name=one].candidates[target=a].weight": "added ->3",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := got["scenes.t.budget_ms"]; !ok {
		t.Errorf("added scene missing: %v", got)
	}
	if same, _ := Diff(a, a); len(same) != 0 {
		t.Fatalf("self diff = %v", same)
	}
}

func TestRoundTripHasNoDiff(t *testing.T) {
	for _, path := range []string{"../../examples/config.yaml"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc config.Document
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		out, _ := yaml.Marshal(doc)
		changes, err := Diff(data, out)
		if err != nil || len(changes) != 0 {
			t.Fatalf("round trip changed %s: %+v %v", path, changes, err)
		}
	}
}

func TestPublishNeedsPushedPlugins(t *testing.T) {
	ctx := context.Background()
	m, mem := manager()
	module := []byte("\x00asm\x01\x00\x00\x00")
	sha := plugin.Sum(module)
	doc := docA + "plugins: {p: {sha256: \"" + sha + "\"}}\n"
	if _, err := m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(doc)}); err == nil || !strings.Contains(err.Error(), "zrctl plugin push") {
		t.Fatalf("missing plugin: %v", err)
	}
	if _, err := plugin.Push(ctx, mem.Get, mem.Put, prefix, module); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(doc)}); err != nil {
		t.Fatal(err)
	}
	// url plugins are not looked up in the store.
	doc2 := docA + "plugins: {p: {sha256: \"" + strings.Repeat("0", 64) + "\", url: \"https://plugins.example.com/p.wasm\"}}\n"
	if _, err := m.Publish(ctx, PublishInput{Release: "r2", Document: []byte(doc2)}); err != nil {
		t.Fatal(err)
	}
}
