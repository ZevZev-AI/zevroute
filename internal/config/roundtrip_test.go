package config

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// Tools that edit releases (zrctl provider, the Console) decode a document,
// change it and encode it again; nothing may be lost on the way.
func TestDocumentRoundTrip(t *testing.T) {
	for _, path := range []string{"../../examples/config.yaml"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc Document
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		out, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		a, err := Load(data, "a", 1, "test")
		if err != nil {
			t.Fatal(err)
		}
		b, err := Load(out, "b", 1, "test")
		if err != nil {
			t.Fatalf("re-encoded document does not load: %v\n%s", err, out)
		}
		var back Document
		_ = yaml.Unmarshal(out, &back)
		again, _ := yaml.Marshal(back)
		if string(again) != string(out) {
			t.Fatal("encoding is not stable")
		}
		if len(a.Scenes) != len(b.Scenes) || len(a.Targets) != len(b.Targets) || len(a.Providers) != len(b.Providers) {
			t.Fatal("round trip lost objects")
		}
	}
}
