package zrctl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/pkg/importer"
)

// pctImporter reads a toy "percent split" format: {"scenes":{name:{"split":
// {"channel":percent},"retries":n,"mystery":x}}}. Channels map to targets of
// the same name; "mystery" has no equivalent.
type pctImporter struct{}

func (pctImporter) Name() string        { return "pct-test" }
func (pctImporter) Description() string { return "test format" }

func (pctImporter) Import(input []byte, opts map[string]string) (importer.Result, error) {
	var src struct {
		Scenes map[string]struct {
			Split   map[string]int `json:"split"`
			Retries *int           `json:"retries"`
			Mystery any            `json:"mystery"`
		} `json:"scenes"`
	}
	if err := json.Unmarshal(input, &src); err != nil {
		return importer.Result{}, err
	}
	base := opts["base_url"]
	var b strings.Builder
	var rep []importer.Entry
	b.WriteString("schema_version: 1\nproviders:\n")
	chans := map[string]bool{}
	for _, sc := range src.Scenes {
		for ch := range sc.Split {
			chans[ch] = true
		}
	}
	for ch := range chans {
		fmt.Fprintf(&b, "  %s: {dialect: openai, base_url: %q}\n", ch, base)
	}
	b.WriteString("targets:\n")
	for ch := range chans {
		fmt.Fprintf(&b, "  %s: {provider: %s, model: m}\n", ch, ch)
	}
	b.WriteString("scenes:\n")
	for name, sc := range src.Scenes {
		fmt.Fprintf(&b, "  %s:\n    budget_ms: 3000\n    hash: {mode: compat, input: \"{request_id}\"}\n    chain:\n      - name: split\n        pick: lane\n        default: skip\n        candidates:\n", name)
		for ch, pct := range sc.Split {
			fmt.Fprintf(&b, "          - {target: %s, weight: %d}\n", ch, pct)
			rep = append(rep, importer.Entry{Source: "scenes." + name + ".split." + ch, Status: importer.Mapped, Target: "scenes." + name + ".chain[0]"})
		}
		retries := 1
		st := importer.Defaulted
		if sc.Retries != nil {
			retries, st = *sc.Retries, importer.Mapped
		}
		fmt.Fprintf(&b, "        max_attempts_per_target: %d\n", retries)
		rep = append(rep, importer.Entry{Source: "scenes." + name + ".retries", Status: st, Target: "scenes." + name + ".chain[0].max_attempts_per_target", CodeConstant: sc.Retries == nil})
		if sc.Mystery != nil {
			rep = append(rep, importer.Entry{Source: "scenes." + name + ".mystery", Status: importer.Unsupported, Note: "no | equivalent"})
		}
	}
	return importer.Result{Document: []byte(b.String()), Report: rep}, nil
}

// ConvertLog reads "<scene> <request id> <channel>" lines; # starts a comment.
func (pctImporter) ConvertLog(line []byte) (importer.Record, bool, error) {
	if bytes.HasPrefix(line, []byte("#")) {
		return importer.Record{}, false, nil
	}
	f := strings.Fields(string(line))
	if len(f) != 3 {
		return importer.Record{}, false, fmt.Errorf("want 3 fields")
	}
	return importer.Record{Scene: f[0], RequestID: f[1], Expected: f[2]}, true, nil
}

func init() { importer.Register(pctImporter{}) }

func TestImportWritesReleaseAndReport(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "legacy.json")
	out, rep := filepath.Join(dir, "release.yaml"), filepath.Join(dir, "report.md")
	_ = os.WriteFile(in, []byte(`{"scenes":{"chat":{"split":{"cheap":70,"official":30},"retries":2}}}`), 0o644)
	args := []string{"--from", "pct-test", "--input", in, "--out", out, "--report", rep, "--opt", "base_url=https://up.example.com/v1"}
	if err := importCmd(args); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	if _, err := config.Load(data, "t", 0, "t"); err != nil {
		t.Fatalf("release invalid: %v\n%s", err, data)
	}
	report, _ := os.ReadFile(rep)
	if !strings.Contains(string(report), "| 3 | 0 | 0 |") {
		t.Fatalf("report:\n%s", report)
	}

	// An unsupported field fails the import (files are still written).
	_ = os.WriteFile(in, []byte(`{"scenes":{"chat":{"split":{"cheap":100},"mystery":1}}}`), 0o644)
	err := importCmd(args)
	if err == nil || !strings.Contains(err.Error(), "1 source fields have no equivalent") {
		t.Fatalf("err = %v", err)
	}
	report, _ = os.ReadFile(rep)
	lines := strings.Split(string(report), "\n")
	var first string
	for _, l := range lines {
		if strings.HasPrefix(l, "| `") {
			first = l
			break
		}
	}
	// Unsupported entries sort first; pipes in notes are escaped; defaulted
	// code constants are labelled.
	if !strings.Contains(first, "unsupported") || !strings.Contains(first, `no \| equivalent`) || !strings.Contains(string(report), "was a code constant") {
		t.Fatalf("report:\n%s", report)
	}
	if err := importCmd(append(args, "--allow-unsupported")); err != nil {
		t.Fatal(err)
	}
}

func TestReplayComparesFirstChoice(t *testing.T) {
	doc := `
schema_version: 1
providers:
  cheap: {dialect: openai, base_url: "https://up.example.com/v1"}
  official: {dialect: openai, base_url: "https://up.example.com/v1"}
targets:
  cheap: {provider: cheap, model: m}
  official: {provider: official, model: m}
scenes:
  chat:
    budget_ms: 3000
    hash: {mode: compat, input: "chat:{request_id}"}
    chain:
      - {name: split, pick: lane, default: skip, candidates: [{target: cheap, weight: 70}, {target: official, weight: 30}]}
      - {name: rest, candidates: [{target: official}]}
`
	snap, err := config.Load([]byte(doc), "t", 0, "t")
	if err != nil {
		t.Fatal(err)
	}
	// Find out what the planner picks for a few ids, then build a log that
	// agrees on all but one.
	var log strings.Builder
	log.WriteString("# header line\n")
	want := 0
	firsts := map[string]bool{}
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("req-%d", i)
		got, _, err := planFirst(snap, importer.Record{Scene: "chat", RequestID: id})
		if err != nil {
			t.Fatal(err)
		}
		firsts[got] = true
		if i == 7 {
			got = "someone-else"
		} else {
			want++
		}
		fmt.Fprintf(&log, "chat %s %s\n", id, got)
	}
	log.WriteString("nope req-x cheap\n")
	var mism bytes.Buffer
	sum, err := replay(snap, strings.NewReader(log.String()), pctImporter{}, &mism, 5)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 51 || sum.Match != want || sum.Skipped != 1 || len(sum.Shown) != 2 {
		t.Fatalf("summary = %+v", sum)
	}
	if !strings.Contains(mism.String(), `"request_id":"req-7"`) || !strings.Contains(mism.String(), `unknown scene`) {
		t.Fatalf("mismatches:\n%s", mism.String())
	}
	if c := sum.Scenes["chat"]; c != [2]int{want, 50} {
		t.Fatalf("scene counts = %v", sum.Scenes)
	}
	// Both channels show up as first choice: the lane split is applied.
	if !firsts["cheap"] || !firsts["official"] || len(firsts) != 2 {
		t.Fatalf("first choices = %v", firsts)
	}
}
