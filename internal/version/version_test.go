package version

import "testing"

func TestString(t *testing.T) {
	old := Version
	t.Cleanup(func() { Version = old })
	Version = "v9.9.9"
	if got := String(); got != "v9.9.9" {
		t.Fatalf("String() = %q", got)
	}
	Version = ""
	// Test binaries carry no module version, so the fallback applies.
	if got := String(); got != "dev" {
		t.Fatalf("String() = %q", got)
	}
}
