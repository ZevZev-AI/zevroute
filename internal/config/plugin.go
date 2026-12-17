package config

import (
	"net/url"
	"regexp"
	"strings"
	"time"
)

// CPlugin is a compiled plugin reference.
type CPlugin struct {
	Name    string
	Spec    Plugin
	SHA256  string // lower-case hex
	Memory  int    // MiB
	Timeout time.Duration
}

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func compilePlugins(e *errs, doc *Document) map[string]*CPlugin {
	out := map[string]*CPlugin{}
	for name, p := range doc.Plugins {
		w := "plugin " + name
		if !namePattern.MatchString(name) {
			e.add("%s: invalid name", w)
		}
		cp := &CPlugin{Name: name, Spec: p, SHA256: strings.ToLower(p.SHA256), Memory: p.MemoryMiB, Timeout: ms(p.TimeoutMS)}
		if !sha256Pattern.MatchString(cp.SHA256) {
			e.add("%s: sha256 must be 64 hex digits", w)
		}
		if p.URL != "" {
			u, err := url.Parse(p.URL)
			if err != nil || u.User != nil || !(u.Scheme == "https" && u.Host != "" || u.Scheme == "file" && u.Path != "") {
				e.add("%s: url must be https:// or file://", w)
			}
		}
		switch {
		case p.MemoryMiB == 0:
			cp.Memory = 32
		case p.MemoryMiB < 1 || p.MemoryMiB > 1024:
			e.add("%s: memory_mib must be within [1, 1024]", w)
		}
		switch {
		case p.TimeoutMS == 0:
			cp.Timeout = 200 * time.Millisecond
		case p.TimeoutMS < 1 || p.TimeoutMS > 10000:
			e.add("%s: timeout_ms must be within [1, 10000]", w)
		}
		out[name] = cp
	}
	return out
}
