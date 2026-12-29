package release

import (
	"context"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/probe"
)

func TestOnboardingLifecycle(t *testing.T) {
	ctx := context.Background()
	m, _ := manager()
	_, _ = m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(docA)})

	var notes []string
	d, err := m.Derive(ctx, func(doc *config.Document) error {
		var err error
		notes, err = AddProvider(doc, ProviderSpec{Name: "acme", BaseURL: "http://acme/v1", Dialect: "openai",
			Models: []string{"gpt-4o-mini", "acme/x-1"}, Tags: []string{"discount"}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 || !strings.Contains(notes[0], "library entry gpt-4o-mini") || !strings.Contains(notes[1], "unknown model") {
		t.Fatalf("notes = %v", notes)
	}
	snap, err := config.Load(d.Document, "d", 0, "t")
	if err != nil {
		t.Fatal(err)
	}
	mini, odd := snap.Targets["acme-gpt-4o-mini"], snap.Targets["acme-acme-x-1"]
	if mini == nil || odd == nil || mini.Provider.Status != config.StatusTesting || !mini.Spec.Capabilities.JSON || odd.Spec.Capabilities.JSON {
		t.Fatalf("targets: %+v %+v", mini, odd)
	}
	changes, _ := Diff(d.Old, d.Document)
	if len(changes) == 0 || d.Base != "r1" {
		t.Fatal("draft has no diff")
	}
	if _, err := m.Publish(ctx, PublishInput{Release: "r2", Document: d.Document}); err != nil {
		t.Fatal(err)
	}

	// Duplicate and invalid names.
	if _, err := m.Derive(ctx, func(doc *config.Document) error {
		_, err := AddProvider(doc, ProviderSpec{Name: "acme", BaseURL: "http://x/v1", Dialect: "openai", Models: []string{"m"}})
		return err
	}); err == nil {
		t.Fatal("duplicate provider accepted")
	}
	if _, err := m.Derive(ctx, func(doc *config.Document) error {
		_, err := AddProvider(doc, ProviderSpec{Name: "Bad Name", BaseURL: "http://x/v1", Dialect: "openai", Models: []string{"m"}})
		return err
	}); err == nil {
		t.Fatal("invalid name accepted")
	}

	// Probe results trim capabilities on promote.
	reports := map[string]probe.Report{
		"acme-gpt-4o-mini": {Results: []probe.Result{{Item: probe.JSON}, {Item: probe.Stream}, {Item: probe.Chat, Pass: true}}},
	}
	var pnotes []string
	d, err = m.Derive(ctx, func(doc *config.Document) error {
		pnotes = ApplyProbe(doc, "acme", reports)
		return SetProviderStatus(doc, "acme", config.StatusEnabled)
	})
	if err != nil || len(pnotes) != 2 {
		t.Fatalf("apply probe: %v %v", pnotes, err)
	}
	snap, _ = config.Load(d.Document, "d", 0, "t")
	if c := snap.Targets["acme-gpt-4o-mini"].Spec.Capabilities; c.JSON || !c.NoStream {
		t.Fatalf("capabilities = %+v", c)
	}
	_, _ = m.Publish(ctx, PublishInput{Release: "r3", Document: d.Document})

	// Removal is refused while a scene names the target.
	_, err = m.Derive(ctx, func(doc *config.Document) error {
		sc := doc.Scenes["s"]
		sc.Chain[0].Candidates = append(sc.Chain[0].Candidates, config.Candidate{Target: "acme-acme-x-1"})
		doc.Scenes["s"] = sc
		_, err := RemoveProvider(doc, "acme")
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "scene s stage one: candidate acme-acme-x-1") {
		t.Fatalf("remove with references: %v", err)
	}
	d, err = m.Derive(ctx, func(doc *config.Document) error {
		_, err := RemoveProvider(doc, "acme")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(d.Document), "acme") {
		t.Fatal("provider not removed")
	}
	if id := NewReleaseID(time.Date(2026, 12, 17, 1, 2, 3, 0, time.UTC), "add", "a/b c"); id != "r-20261217-010203-add-a-b-c" || !ValidID(id) {
		t.Fatalf("id = %s", id)
	}
}

func TestDiscoverAndAddModels(t *testing.T) {
	ctx := context.Background()
	m, _ := manager()
	_, _ = m.Publish(ctx, PublishInput{Release: "r1", Document: []byte(docA)})
	// A provider may start without targets.
	d, err := m.Derive(ctx, func(doc *config.Document) error {
		_, err := AddProvider(doc, ProviderSpec{Name: "acme", BaseURL: "http://acme/v1", Dialect: "openai", Models: []string{"gpt-4o-mini"}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = m.Publish(ctx, PublishInput{Release: "r2", Document: d.Document})
	var doc config.Document
	if err := yaml.Unmarshal(d.Document, &doc); err != nil {
		t.Fatal(err)
	}
	cands := DescribeModels(&doc, "acme", []string{"text-embedding-3-small", "gpt-4o-mini", "acme-x"})
	if len(cands) != 3 || cands[0].ID != "acme-x" || cands[0].Library != "" ||
		cands[1].Target != "acme-gpt-4o-mini" || !cands[1].JSON ||
		!cands[2].Embedding {
		t.Fatalf("candidates = %+v", cands)
	}
	d, err = m.Derive(ctx, func(doc *config.Document) error {
		_, err := AddModels(doc, "acme", []string{"acme-x", "text-embedding-3-small"}, false)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := config.Load(d.Document, "d", 0, "t")
	if snap.Targets["acme-acme-x"] == nil || !snap.Targets["acme-text-embedding-3-small"].Spec.Capabilities.Embedding {
		t.Fatalf("targets not added: %s", d.Document)
	}
	_, _ = m.Publish(ctx, PublishInput{Release: "r3", Document: d.Document})
	for _, c := range []struct {
		models []string
		force  bool
		status string
		want   string
	}{
		{[]string{"acme-x"}, false, "", "already has target"},
		{[]string{"new-1"}, false, config.StatusEnabled, "new targets may receive traffic"},
		{nil, false, "", "no models"},
	} {
		_, err := m.Derive(ctx, func(doc *config.Document) error {
			if c.status != "" {
				_ = SetProviderStatus(doc, "acme", c.status)
			}
			_, err := AddModels(doc, "acme", c.models, c.force)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: err = %v, want %q", c.models, err, c.want)
		}
	}
	// Probe failures trim media inputs (image, audio, video) and native parameters.
	_, err = m.Derive(ctx, func(doc *config.Document) error {
		tg := doc.Targets["acme-acme-x"]
		tg.Capabilities.Modalities = []string{"text", "image", "audio", "video"}
		tg.Native = map[string][]string{"seed": nil, "reasoning_effort": nil}
		doc.Targets["acme-acme-x"] = tg
		notes := ApplyProbe(doc, "acme", map[string]probe.Report{"acme-acme-x": {Results: []probe.Result{
			{Item: probe.Image}, {Item: probe.Audio, Pass: true}, {Item: probe.Video}, {Item: probe.Native, FailedKeys: []string{"seed"}},
		}}})
		tg = doc.Targets["acme-acme-x"]
		if len(notes) != 3 || strings.Join(tg.Capabilities.Modalities, ",") != "text,audio" || len(tg.Native) != 1 || !hasKey(tg.Native, "reasoning_effort") {
			t.Fatalf("notes = %v target = %+v", notes, tg)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func hasKey(m map[string][]string, k string) bool { _, ok := m[k]; return ok }
