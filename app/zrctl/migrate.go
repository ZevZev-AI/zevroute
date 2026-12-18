package zrctl

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/pkg/importer"
)

// multiFlag collects repeated key=value flags.
type multiFlag map[string]string

func (m multiFlag) String() string { return "" }
func (m multiFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return fmt.Errorf("want key=value, got %q", v)
	}
	m[k] = val
	return nil
}

// importCmd translates another gateway's configuration (design §16.2).
func importCmd(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	from := fs.String("from", "", "importer name (see --list)")
	input := fs.String("input", "", "source configuration file")
	out := fs.String("out", "release.yaml", "where to write the release")
	reportPath := fs.String("report", "import-report.md", "where to write the field-by-field report")
	list := fs.Bool("list", false, "list the importers in this build")
	allow := fs.Bool("allow-unsupported", false, "exit 0 even when the report has unsupported entries")
	opts := multiFlag{}
	fs.Var(opts, "opt", "importer option key=value (repeatable)")
	_ = fs.Parse(args)
	if *list {
		names := importer.Names()
		if len(names) == 0 {
			fmt.Println("no importers in this build; importers are code registered by a build that links app/zrctl (see pkg/importer)")
		}
		for _, n := range names {
			imp, _ := importer.Lookup(n)
			fmt.Printf("%-24s %s\n", n, imp.Description())
		}
		return nil
	}
	imp, ok := importer.Lookup(*from)
	if !ok {
		return fmt.Errorf("unknown importer %q (have %v)", *from, importer.Names())
	}
	data, err := os.ReadFile(*input)
	if err != nil {
		return err
	}
	res, err := imp.Import(data, opts)
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}
	// The output must be a release the gateway accepts as is.
	if _, err := config.Load(res.Document, "import", 0, "import"); err != nil {
		return fmt.Errorf("importer %s produced an invalid release: %w", *from, err)
	}
	if err := os.WriteFile(*out, res.Document, 0o644); err != nil {
		return err
	}
	counts := map[importer.Status]int{}
	for _, e := range res.Report {
		counts[e.Status]++
	}
	if err := os.WriteFile(*reportPath, []byte(renderImportReport(*from, *input, res.Report)), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s and %s: %d mapped, %d defaulted, %d unsupported\n", *out, *reportPath,
		counts[importer.Mapped], counts[importer.Defaulted], counts[importer.Unsupported])
	if n := counts[importer.Unsupported]; n > 0 && !*allow {
		return fmt.Errorf("%d source fields have no equivalent; see %s", n, *reportPath)
	}
	return nil
}

func renderImportReport(from, input string, entries []importer.Entry) string {
	sorted := append([]importer.Entry(nil), entries...)
	rank := map[importer.Status]int{importer.Unsupported: 0, importer.Defaulted: 1, importer.Mapped: 2}
	sort.SliceStable(sorted, func(i, j int) bool {
		if rank[sorted[i].Status] != rank[sorted[j].Status] {
			return rank[sorted[i].Status] < rank[sorted[j].Status]
		}
		return sorted[i].Source < sorted[j].Source
	})
	var b strings.Builder
	fmt.Fprintf(&b, "# Import report\n\nImporter `%s`, input `%s`.\n\n", from, input)
	counts := map[importer.Status]int{}
	for _, e := range entries {
		counts[e.Status]++
	}
	fmt.Fprintf(&b, "| mapped | defaulted | unsupported |\n|---|---|---|\n| %d | %d | %d |\n\n", counts[importer.Mapped], counts[importer.Defaulted], counts[importer.Unsupported])
	b.WriteString("| Source | Status | Target | Note |\n|---|---|---|---|\n")
	for _, e := range sorted {
		note := e.Note
		if e.CodeConstant {
			note = strings.TrimSpace("was a code constant. " + note)
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", mdCell(e.Source), e.Status, codeOrEmpty(e.Target), mdCell(note))
	}
	return b.String()
}

func codeOrEmpty(s string) string {
	if s == "" {
		return ""
	}
	return "`" + mdCell(s) + "`"
}

func mdCell(s string) string {
	return strings.NewReplacer("|", `\|`, "\n", " ").Replace(s)
}

// replayCmd drives the planner with a request log and compares its first
// choice with the source system's (design §16.3).
func replayCmd(args []string) error {
	fs := flag.NewFlagSet("replay", flag.ExitOnError)
	path := fs.String("config", "", "release file to replay against")
	logPath := fs.String("log", "", "request log: JSON lines of pkg/importer.Record, or the source format with --from")
	from := fs.String("from", "", "importer whose log converter reads --log")
	reportPath := fs.String("report", "", "write mismatches as JSON lines here")
	minRate := fs.Float64("min-rate", 1, "exit non-zero when the match rate is below this (0..1)")
	show := fs.Int("show", 20, "mismatches to print")
	_ = fs.Parse(args)
	snap, _, err := load(*path)
	if err != nil {
		return err
	}
	var conv importer.LogConverter
	if *from != "" {
		imp, ok := importer.Lookup(*from)
		if !ok {
			return fmt.Errorf("unknown importer %q", *from)
		}
		if conv, ok = imp.(importer.LogConverter); !ok {
			return fmt.Errorf("importer %s cannot read logs", *from)
		}
	}
	in, err := os.Open(*logPath)
	if err != nil {
		return err
	}
	defer in.Close()
	var report io.Writer = io.Discard
	if *reportPath != "" {
		f, err := os.Create(*reportPath)
		if err != nil {
			return err
		}
		defer f.Close()
		report = f
	}
	sum, err := replay(snap, in, conv, report, *show)
	if err != nil {
		return err
	}
	fmt.Print(sum.String())
	if sum.Total == 0 {
		return errors.New("no records replayed")
	}
	if sum.Rate() < *minRate {
		return fmt.Errorf("match rate %.4f below --min-rate %.4f", sum.Rate(), *minRate)
	}
	return nil
}

// replaySummary aggregates a replay.
type replaySummary struct {
	Total, Match, Skipped int
	Scenes                map[string][2]int // scene -> [match, total]
	Shown                 []mismatch
}

type mismatch struct {
	RequestID string `json:"request_id"`
	Scene     string `json:"scene"`
	Expected  string `json:"expected"`
	Got       string `json:"got"`
	Rule      string `json:"rule,omitempty"`
	Variant   string `json:"variant,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (s replaySummary) Rate() float64 {
	if s.Total == 0 {
		return 0
	}
	return float64(s.Match) / float64(s.Total)
}

func (s replaySummary) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "replayed %d records: %d match (%.2f%%)", s.Total, s.Match, 100*s.Rate())
	if s.Skipped > 0 {
		fmt.Fprintf(&b, ", %d lines skipped", s.Skipped)
	}
	b.WriteString("\n")
	names := make([]string, 0, len(s.Scenes))
	for n := range s.Scenes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := s.Scenes[n]
		fmt.Fprintf(&b, "  %-28s %d/%d\n", n, c[0], c[1])
	}
	for _, m := range s.Shown {
		if m.Error != "" {
			fmt.Fprintf(&b, "  ✗ %s scene=%s expected=%s: %s\n", m.RequestID, m.Scene, m.Expected, m.Error)
			continue
		}
		fmt.Fprintf(&b, "  ✗ %s scene=%s expected=%s got=%s", m.RequestID, m.Scene, m.Expected, m.Got)
		if m.Rule != "" {
			fmt.Fprintf(&b, " rule=%s", m.Rule)
		}
		if m.Variant != "" {
			fmt.Fprintf(&b, " variant=%s", m.Variant)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// replay plans every record with all targets healthy and no switches: the
// comparison is about routing policy, not about the source system's health
// at the time.
func replay(snap *config.Snapshot, in io.Reader, conv importer.LogConverter, report io.Writer, show int) (replaySummary, error) {
	sum := replaySummary{Scenes: map[string][2]int{}}
	enc := json.NewEncoder(report)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	line := 0
	for sc.Scan() {
		line++
		raw := sc.Bytes()
		if len(strings.TrimSpace(string(raw))) == 0 {
			continue
		}
		var rec importer.Record
		if conv != nil {
			r, ok, err := conv.ConvertLog(raw)
			if err != nil {
				return sum, fmt.Errorf("log line %d: %w", line, err)
			}
			if !ok {
				sum.Skipped++
				continue
			}
			rec = r
		} else if err := json.Unmarshal(raw, &rec); err != nil {
			return sum, fmt.Errorf("log line %d: %w", line, err)
		}
		got, p, perr := planFirst(snap, rec)
		sum.Total++
		c := sum.Scenes[rec.Scene]
		c[1]++
		if perr == nil && got == rec.Expected {
			sum.Match++
			c[0]++
			sum.Scenes[rec.Scene] = c
			continue
		}
		sum.Scenes[rec.Scene] = c
		m := mismatch{RequestID: rec.RequestID, Scene: rec.Scene, Expected: rec.Expected, Got: got}
		if perr != nil {
			m.Error = perr.Error()
		} else {
			m.Rule, m.Variant = p.Rule, p.Variant
		}
		_ = enc.Encode(m)
		if len(sum.Shown) < show {
			sum.Shown = append(sum.Shown, m)
		}
	}
	return sum, sc.Err()
}

func planFirst(snap *config.Snapshot, rec importer.Record) (string, *planner.Plan, error) {
	sc := snap.Scenes[rec.Scene]
	if sc == nil {
		return "", nil, fmt.Errorf("unknown scene %q", rec.Scene)
	}
	f := request.Features{
		Op: sc.Operation, Model: request.NormalizeModel(rec.Model), Caller: rec.Caller, Scene: rec.Scene, RequestID: rec.RequestID, RouteKey: rec.RouteKey,
		Modalities: map[string]bool{"text": true}, Stream: rec.Stream, JSON: rec.JSON, Tools: rec.Tools, Native: map[string]string{},
	}
	for _, m := range rec.Modalities {
		f.Modalities[m] = true
	}
	for k, v := range rec.Native {
		f.Native[k] = v
	}
	at := rec.Time
	if at.IsZero() {
		at = time.Now()
	}
	p := planner.BuildEnv(sc, f, planner.Env{Health: simHealth{}, Targets: snap.Targets}, at)
	return p.First(), p, nil
}
