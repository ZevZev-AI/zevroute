// Package importer is the extension point for translating another gateway's
// routing configuration into a ZevRoute release (design §16).
//
// Importers are code for one specific source format. They are registered
// from an init function in a build that also links app/zrctl:
//
//	func init() { importer.Register(myImporter{}) }
//
// and run with `zrctl import --from <name>`. The result is a release document
// that `zrctl validate/plan/publish` accept as is, plus a field-by-field
// report. A report without unsupported entries is the migration bar.
//
// An importer may also implement LogConverter so `zrctl replay --from <name>`
// can compare the new planner's first choice against the source system's
// request log.
package importer

import (
	"fmt"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Status classifies one source field.
type Status string

const (
	// Mapped: translated; Target names where it went.
	Mapped Status = "mapped"
	// Defaulted: not set in the source; the source system's implicit
	// default was written out explicitly (Note says where it came from).
	Defaulted Status = "defaulted"
	// Unsupported: no equivalent. Any such entry is a capability gap.
	Unsupported Status = "unsupported"
)

// Entry is one line of the report.
type Entry struct {
	Source string `json:"source"`
	Status Status `json:"status"`
	Target string `json:"target,omitempty"`
	Note   string `json:"note,omitempty"`
	// CodeConstant marks behaviour that was hard-coded in the source system
	// and is now explicit configuration.
	CodeConstant bool `json:"code_constant,omitempty"`
}

// Result of one import.
type Result struct {
	// Document is the release, YAML or JSON.
	Document []byte
	Report   []Entry
}

// Importer translates one source format.
type Importer interface {
	Name() string
	// Description is one line for `zrctl import --list`.
	Description() string
	// Import translates input. Options come from repeated --opt key=value.
	Import(input []byte, opts map[string]string) (Result, error)
}

// Record is one request of a source system's log, in ZevRoute's terms.
type Record struct {
	Time       time.Time         `json:"time"`
	Scene      string            `json:"scene"`
	Model      string            `json:"model,omitempty"`
	Caller     string            `json:"caller,omitempty"`
	RequestID  string            `json:"request_id"`
	RouteKey   string            `json:"route_key,omitempty"`
	Modalities []string          `json:"modalities,omitempty"`
	Stream     bool              `json:"stream,omitempty"`
	JSON       bool              `json:"json,omitempty"`
	Tools      bool              `json:"tools,omitempty"`
	Native     map[string]string `json:"native,omitempty"`
	// Expected is the target the source system chose first.
	Expected string `json:"expected"`
}

// LogConverter turns one line of the source system's log into a Record. ok
// is false for lines that are not routing decisions.
type LogConverter interface {
	ConvertLog(line []byte) (rec Record, ok bool, err error)
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

var (
	mu        sync.RWMutex
	importers = map[string]Importer{}
)

// Register adds an importer; it panics on an invalid or duplicate name.
func Register(i Importer) {
	mu.Lock()
	defer mu.Unlock()
	name := i.Name()
	if !namePattern.MatchString(name) {
		panic(fmt.Sprintf("importer: invalid name %q", name))
	}
	if _, dup := importers[name]; dup {
		panic(fmt.Sprintf("importer: %q registered twice", name))
	}
	importers[name] = i
}

// Lookup returns a registered importer.
func Lookup(name string) (Importer, bool) {
	mu.RLock()
	defer mu.RUnlock()
	i, ok := importers[name]
	return i, ok
}

// Names lists registered importers, sorted.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(importers))
	for n := range importers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
