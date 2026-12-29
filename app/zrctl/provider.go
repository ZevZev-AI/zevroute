package zrctl

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/instance"
	"github.com/ZevZev-AI/zevroute/internal/probe"
	"github.com/ZevZev-AI/zevroute/internal/release"
	"github.com/ZevZev-AI/zevroute/internal/secrets"
)

func providerCmd(args []string) error {
	if len(args) == 0 {
		usage()
	}
	switch args[0] {
	case "add":
		return providerAdd(args[1:])
	case "test":
		return providerTest(args[1:])
	case "models":
		return providerModels(args[1:])
	case "promote":
		return providerPromote(args[1:])
	case "disable":
		return providerSetStatus(args[1:], config.StatusDisabled)
	case "list":
		return providerList(args[1:])
	case "remove":
		return providerRemove(args[1:])
	}
	usage()
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseVars(s string) (map[string]string, error) {
	if s == "" {
		return nil, nil
	}
	out := map[string]string{}
	for _, kv := range splitList(s) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return nil, fmt.Errorf("want k=v, got %q", kv)
		}
		out[k] = v
	}
	return out, nil
}

// readKeys reads one key per non-empty line from stdin, or from the given
// environment variables. Keys never come from argv.
func readKeys(fromEnv []string, stdin bool) ([]string, error) {
	var keys []string
	for _, name := range fromEnv {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			return nil, fmt.Errorf("%s is empty", name)
		}
		keys = append(keys, v)
	}
	if stdin {
		if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprintln(os.Stderr, "paste the keys, one per line, then Ctrl-D:")
		}
		sc := bufio.NewScanner(io.LimitReader(os.Stdin, 1<<20))
		for sc.Scan() {
			if k := strings.TrimSpace(sc.Text()); k != "" {
				keys = append(keys, k)
			}
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	if len(keys) > 32 {
		return nil, errors.New("at most 32 keys")
	}
	return keys, nil
}

// publishDraft prints the diff of d and publishes it unless dryRun.
func publishDraft(f *ctl, d release.Draft, action, subject, note string, dryRun bool) error {
	changes, err := release.Diff(d.Old, d.Document)
	if err != nil {
		return err
	}
	fmt.Printf("--- %s\n+++ (new)\n", orNone(d.Base))
	for _, c := range changes {
		switch c.Kind {
		case "added":
			fmt.Printf("+ %s: %s\n", c.Path, c.To)
		case "removed":
			fmt.Printf("- %s: %s\n", c.Path, c.From)
		default:
			fmt.Printf("~ %s: %s -> %s\n", c.Path, c.From, c.To)
		}
	}
	if dryRun {
		fmt.Println("(dry run: nothing published)")
		return nil
	}
	id := release.NewReleaseID(time.Now(), action, subject)
	a, err := f.manager().Publish(f.ctx, release.PublishInput{Release: id, Document: d.Document, By: f.username, Note: note})
	if err != nil {
		return err
	}
	fmt.Printf("published %s (previous: %s)\n", a.Release, orNone(a.Previous))
	return waitConverged(f, a.Release, 10*time.Second)
}

func providerAdd(args []string) error {
	f := newCtl("provider add")
	var s release.ProviderSpec
	f.fs.StringVar(&s.Dialect, "dialect", "openai", "dialect (zrctl dialect list)")
	f.fs.StringVar(&s.BaseURL, "base-url", "", "upstream base URL")
	models := f.fs.String("models", "", "comma-separated upstream model ids (may be empty: list them later with zrctl provider models)")
	tags := f.fs.String("tags", "", "comma-separated tags for stage selectors")
	f.fs.StringVar(&s.FaultDomain, "fault-domain", "", "fault domain (default: provider name)")
	f.fs.StringVar(&s.SubmitSemantics, "submit-semantics", "", "stateless (default), billed_once or creates_job")
	f.fs.IntVar(&s.Priority, "priority", 0, "selector priority (higher first)")
	f.fs.IntVar(&s.Weight, "weight", 0, "selector weight")
	vars := f.fs.String("dialect-vars", "", "dialect vars k=v,...")
	dialectFile := f.fs.String("dialect-file", "", "YAML file with a custom dialect to add to the release (named after the provider unless it has name:)")
	keysStdin := f.fs.Bool("keys-stdin", false, "read API keys from stdin, one per line")
	keysEnv := f.fs.String("keys-from-env", "", "comma-separated environment variables holding API keys")
	note := f.fs.String("note", "", "release note")
	dryRun := f.fs.Bool("dry-run", false, "show the change without publishing")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl provider add NAME --base-url URL [--models m1,m2] [--keys-stdin] ...")
	}
	s.Name, s.Models, s.Tags = pos[0], splitList(*models), splitList(*tags)
	if s.DialectVars, err = parseVars(*vars); err != nil {
		return err
	}
	keys, err := readKeys(splitList(*keysEnv), *keysStdin)
	if err != nil {
		return err
	}
	var dialect *config.Dialect
	if *dialectFile != "" {
		data, err := os.ReadFile(*dialectFile)
		if err != nil {
			return err
		}
		var withName struct {
			Name string `json:"name"`
		}
		_ = yaml.Unmarshal(data, &withName)
		var d config.Dialect
		if err := yaml.UnmarshalStrict(stripName(data), &d); err != nil {
			return fmt.Errorf("--dialect-file: %w", err)
		}
		dialect = &d
		s.Dialect = s.Name
		if withName.Name != "" {
			s.Dialect = withName.Name
		}
	}
	ids := make([]string, len(keys))
	for i := range keys {
		ids[i] = fmt.Sprintf("%s-k%d", s.Name, i+1)
		s.Credentials = append(s.Credentials, secrets.RefScheme+ids[i])
	}
	var notes []string
	d, err := f.manager().Derive(f.ctx, func(doc *config.Document) error {
		if dialect != nil {
			if doc.Dialects == nil {
				doc.Dialects = map[string]config.Dialect{}
			}
			if _, exists := doc.Dialects[s.Dialect]; exists {
				return fmt.Errorf("dialect %s already exists in the release", s.Dialect)
			}
			doc.Dialects[s.Dialect] = *dialect
		}
		var err error
		notes, err = release.AddProvider(doc, s)
		return err
	})
	if err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Println("note:", n)
	}
	if !*dryRun {
		// Secrets first: the release must not reference missing ids.
		for i, k := range keys {
			sealed, err := secrets.Put(f.ctx, f.kv, *f.prefix, ids[i], k, f.username, time.Now())
			if err != nil {
				return fmt.Errorf("storing key %d: %w", i+1, err)
			}
			fmt.Printf("stored secret://%s (…%s)\n", ids[i], sealed.Last4)
		}
	}
	if err := publishDraft(f, d, "add", s.Name, *note, *dryRun); err != nil {
		return err
	}
	if !*dryRun {
		fmt.Printf("%s is in status testing (no live traffic). Next: zrctl provider test %s\n", s.Name, s.Name)
	}
	return nil
}

// stripName drops a top-level name: line, which is not a dialect field.
func stripName(data []byte) []byte {
	var out [][]byte
	for _, line := range bytes.Split(data, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("name:")) {
			continue
		}
		out = append(out, line)
	}
	return bytes.Join(out, []byte("\n"))
}

// pickInstance returns the admin URL of an instance on the active release.
func pickInstance(f *ctl) (string, error) {
	st, err := f.manager().Status(f.ctx)
	if err != nil {
		return "", err
	}
	for _, i := range st.Instances {
		if i.Release == st.Active.Release && i.Admin != "" {
			return instance.AdminURL(i), nil
		}
	}
	return "", errors.New("no live instance on the active release; pass --via http://ADMIN_ADDR")
}

func providerTest(args []string) error {
	f := newCtl("provider test")
	targets := f.fs.String("targets", "", "comma-separated targets (default: all of the provider's)")
	items := f.fs.String("items", "", "comma-separated items: auth,chat,stream,json,tools,image,audio,video,native,invalid,latency,embed (default: all but tools)")
	samples := f.fs.Int("samples", 3, "latency samples")
	via := f.fs.String("via", "", "gateway admin URL to run the probe on (default: a live instance)")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl provider test NAME")
	}
	if _, err := probe.ParseItems(*items); err != nil {
		return err
	}
	base := *via
	if base == "" {
		if base, err = pickInstance(f); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "probing %s via %s (this makes real upstream calls)\n", pos[0], base)
	reports, err := probe.Remote(context.Background(), base, pos[0], splitList(*targets), *items, *samples)
	if err != nil {
		return err
	}
	for _, r := range reports {
		if err := probe.Save(f.ctx, f.kv, *f.prefix, r); err != nil {
			return err
		}
	}
	if *jsonOut {
		return printJSON(reports)
	}
	failed := false
	for _, r := range reports {
		verdict := "PASS"
		if !r.Pass {
			verdict, failed = "FAIL", true
		}
		fmt.Printf("%s  %s (%s)\n", verdict, r.Target, r.Model)
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		for _, x := range r.Results {
			mark := "ok"
			switch {
			case x.Skipped:
				mark = "skip"
			case !x.Pass:
				mark = "FAIL"
			}
			fmt.Fprintf(w, "    %s\t%s\t%dms\t%s\n", x.Item, mark, x.MS, x.Detail)
		}
		_ = w.Flush()
	}
	if failed {
		fmt.Println("Failed capabilities are removed on promote; failed auth/chat/invalid block promotion (--force overrides).")
	}
	return nil
}

// providerModels lists the provider's upstream models (through a live
// gateway, which can open the keys) and optionally adds targets for them.
func providerModels(args []string) error {
	f := newCtl("provider models")
	add := f.fs.String("add", "", "comma-separated models to add as targets")
	addNew := f.fs.Bool("add-new", false, "add a target for every listed model that has none")
	force := f.fs.Bool("force", false, "add targets to a provider that takes traffic")
	via := f.fs.String("via", "", "gateway admin URL to run the listing on (default: a live instance)")
	note := f.fs.String("note", "", "release note")
	dryRun := f.fs.Bool("dry-run", false, "show the change without publishing")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl provider models NAME [--add m1,m2 | --add-new] [--force]")
	}
	name := pos[0]
	base := *via
	if base == "" {
		if base, err = pickInstance(f); err != nil {
			return err
		}
	}
	ids, err := probe.RemoteModels(context.Background(), base, name)
	if err != nil {
		return err
	}
	cur, _, err := f.manager().Current(f.ctx)
	if err != nil {
		return err
	}
	var doc config.Document
	if cur.Release != "" {
		data, err := f.manager().Document(f.ctx, cur.Release)
		if err != nil {
			return err
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return err
		}
	}
	cands := release.DescribeModels(&doc, name, ids)
	var toAdd []string
	if *addNew {
		for _, c := range cands {
			if c.Target == "" {
				toAdd = append(toAdd, c.ID)
			}
		}
	}
	listed := map[string]bool{}
	for _, id := range ids {
		listed[id] = true
	}
	for _, m := range splitList(*add) {
		if !listed[m] {
			fmt.Fprintf(os.Stderr, "warning: %s is not in the upstream list\n", m)
		}
		toAdd = append(toAdd, m)
	}
	if len(toAdd) == 0 {
		if *jsonOut {
			return printJSON(cands)
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "MODEL\tTARGET\tLIBRARY\tCAPABILITIES")
		for _, c := range cands {
			caps := strings.Join(c.Modalities, ",")
			for _, x := range []struct {
				on   bool
				name string
			}{{c.JSON, "json"}, {c.Tools, "tools"}, {c.Embedding, "embedding"}} {
				if x.on {
					caps += " " + x.name
				}
			}
			caps = strings.TrimSpace(caps)
			if c.Library == "" {
				caps = "text (not in the library)"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", c.ID, orDash(c.Target), orDash(c.Library), caps)
		}
		_ = w.Flush()
		fmt.Printf("%d models. Add targets with --add m1,m2 or --add-new.\n", len(cands))
		return nil
	}
	var notes []string
	d, err := f.manager().Derive(f.ctx, func(doc *config.Document) error {
		var err error
		notes, err = release.AddModels(doc, name, toAdd, *force)
		return err
	})
	if err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Println("note:", n)
	}
	if err := publishDraft(f, d, "models", name, *note, *dryRun); err != nil {
		return err
	}
	if !*dryRun {
		fmt.Printf("Next: zrctl provider test %s\n", name)
	}
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func providerPromote(args []string) error {
	f := newCtl("provider promote")
	to := f.fs.String("to", config.StatusEnabled, "canary or enabled (shadow is accepted but receives no traffic yet)")
	force := f.fs.Bool("force", false, "promote without a passing probe")
	note := f.fs.String("note", "", "release note")
	dryRun := f.fs.Bool("dry-run", false, "show the change without publishing")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl provider promote NAME --to canary|enabled")
	}
	name := pos[0]
	reports, err := probe.Latest(f.ctx, f.kv, *f.prefix, name)
	if err != nil {
		return err
	}
	var notes []string
	d, err := f.manager().Derive(f.ctx, func(doc *config.Document) error {
		var err error
		notes, err = release.Promote(doc, name, *to, reports, *force)
		return err
	})
	if err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Println("note:", n)
	}
	return publishDraft(f, d, "promote", name, release.PromoteNote(*note, *force), *dryRun)
}

func providerSetStatus(args []string, status string) error {
	f := newCtl("provider " + status)
	note := f.fs.String("note", "", "release note")
	dryRun := f.fs.Bool("dry-run", false, "show the change without publishing")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl provider disable NAME")
	}
	d, err := f.manager().Derive(f.ctx, func(doc *config.Document) error {
		return release.SetProviderStatus(doc, pos[0], status)
	})
	if err != nil {
		return err
	}
	return publishDraft(f, d, status, pos[0], *note, *dryRun)
}

func providerRemove(args []string) error {
	f := newCtl("provider remove")
	deleteSecrets := f.fs.Bool("delete-secrets", false, "also delete the provider's managed secrets")
	note := f.fs.String("note", "", "release note")
	dryRun := f.fs.Bool("dry-run", false, "show the change without publishing")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl provider remove NAME")
	}
	var secretIDs []string
	d, err := f.manager().Derive(f.ctx, func(doc *config.Document) error {
		var err error
		secretIDs, err = release.RemoveProvider(doc, pos[0])
		return err
	})
	if err != nil {
		return err
	}
	if err := publishDraft(f, d, "remove", pos[0], *note, *dryRun); err != nil {
		return err
	}
	if *deleteSecrets && !*dryRun {
		for _, id := range secretIDs {
			if ok, err := secrets.Delete(f.ctx, f.kv, *f.prefix, id); err != nil {
				return err
			} else if ok {
				fmt.Println("deleted secret", id)
			}
		}
	}
	return nil
}

func providerList(args []string) error {
	f := newCtl("provider list")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	cur, _, err := f.manager().Current(f.ctx)
	if err != nil {
		return err
	}
	if cur.Release == "" {
		fmt.Println("no active release")
		return nil
	}
	data, err := f.manager().Document(f.ctx, cur.Release)
	if err != nil {
		return err
	}
	snap, err := config.Load(data, cur.Release, 0, "list")
	if err != nil {
		return err
	}
	type row struct {
		Name    string   `json:"name"`
		Status  string   `json:"status"`
		Dialect string   `json:"dialect"`
		Tags    []string `json:"tags,omitempty"`
		Targets []string `json:"targets"`
		Probe   string   `json:"probe"`
	}
	var rows []row
	for name, p := range snap.Providers {
		r := row{Name: name, Status: p.Status, Dialect: p.Spec.Dialect, Tags: p.Spec.Tags, Probe: "never"}
		for tn, t := range snap.Targets {
			if t.Provider == p {
				r.Targets = append(r.Targets, tn)
			}
		}
		sort.Strings(r.Targets)
		if reps, err := probe.Latest(f.ctx, f.kv, *f.prefix, name); err == nil && len(reps) > 0 {
			pass, last := 0, time.Time{}
			for _, rep := range reps {
				if rep.Pass {
					pass++
				}
				if rep.At.After(last) {
					last = rep.At
				}
			}
			r.Probe = fmt.Sprintf("%d/%d pass, %s ago", pass, len(reps), time.Since(last).Round(time.Second))
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	if *jsonOut {
		return printJSON(rows)
	}
	fmt.Println("release", cur.Release)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PROVIDER\tSTATUS\tDIALECT\tTAGS\tTARGETS\tPROBE")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, r.Status, r.Dialect, strings.Join(r.Tags, ","), strings.Join(r.Targets, ","), r.Probe)
	}
	return w.Flush()
}
