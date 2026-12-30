package credential

import (
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
)

func TestKeyBaseURL(t *testing.T) {
	prov := &config.CProvider{Name: "p", Spec: config.Provider{
		BaseURL:         "https://api.example.com/v1",
		KeyBaseURLHosts: []string{"eu.example.com", "10.0.0.1:8443"},
	}}
	cases := []struct {
		raw string
		ok  bool
	}{
		{"https://eu.example.com/v1", true},
		{"https://EU.example.com/v1/", true},
		{"https://api.example.com/v2", true}, // the provider's own host
		{"https://10.0.0.1:8443/v1", true},
		{"https://10.0.0.1/v1", false},
		{"https://eu.example.com:444/v1", false},
		{"http://eu.example.com/v1", false}, // no downgrade from https
		{"https://user:pw@eu.example.com/v1", false},
		{"https://eu.example.com/v1?x=1", false},
		{"https://evil.example.com/v1", false},
		{"ftp://eu.example.com", false},
	}
	for _, c := range cases {
		if got := AllowedBaseURL(prov, c.raw); got != c.ok {
			t.Errorf("%s: %v, want %v", c.raw, got, c.ok)
		}
	}

	split := []struct {
		v, key, base string
		err          bool
	}{
		{"plain-key", "plain-key", "", false},
		{`{"key":"k","base_url":"https://eu.example.com/v1/"}`, "k", "https://eu.example.com/v1", false},
		{`{"key":"k"}`, "k", "", false},
		{`{"key":"k","base_url":"https://evil.example.com"}`, "", "", true},
		{`{"key":""}`, "", "", true},
		{`{"type":"service_account"}`, `{"type":"service_account"}`, "", false},
	}
	for _, c := range split {
		k, b, err := splitKey(prov, c.v)
		if (err != nil) != c.err || k != c.key || b != c.base {
			t.Errorf("%s: %q %q %v", c.v, k, b, err)
		}
	}
	// Without the list a JSON credential is the key itself.
	plain := &config.CProvider{Spec: config.Provider{BaseURL: "https://api.example.com"}}
	if k, b, _ := splitKey(plain, `{"key":"k","base_url":"https://eu.example.com"}`); b != "" || k == "k" {
		t.Errorf("no list: %q %q", k, b)
	}

	t.Setenv("ZR_T_KEYURL", `{"key":"k","base_url":"https://eu.example.com/v1"}`)
	prov.Spec.Credentials = []config.CredentialRef{{Ref: "env://ZR_T_KEYURL"}}
	key, err := NewPools().Pick(prov, nil, time.Now())
	if err != nil || key.Value != "k" || key.BaseURL != "https://eu.example.com/v1" {
		t.Fatalf("pick: %+v %v", key, err)
	}
}
