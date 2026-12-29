package zrctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/release"
)

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func publish(args []string) error {
	f := newCtl("publish")
	path := f.fs.String("config", "", "configuration file")
	id := f.fs.String("release", "", "release id")
	note := f.fs.String("note", "", "note")
	wait := f.fs.Duration("wait", 0, "wait up to this long for every instance to load the release")
	allowMissing := f.fs.Bool("allow-missing-secrets", false, "publish even if referenced secret:// ids do not exist")
	skipInst := f.fs.Bool("skip-instance-check", false, "publish even if live instances cannot load this schema_version")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	data, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	a, err := f.manager().Publish(f.ctx, release.PublishInput{
		Release: *id, Document: data, By: f.username, Note: *note,
		AllowMissingSecrets: *allowMissing, SkipInstanceCheck: *skipInst,
	})
	if err != nil {
		return err
	}
	fmt.Printf("published %s (previous: %s)\n", a.Release, orNone(a.Previous))
	return waitConverged(f, a.Release, *wait)
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// waitConverged polls the instance registry until every live instance runs
// rel or wait elapses (wait 0: report once).
func waitConverged(f *ctl, rel string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		st, err := f.manager().Status(context.Background())
		if err != nil {
			return err
		}
		n := len(st.Instances)
		if n == 0 {
			fmt.Println("no instances registered")
			return nil
		}
		var rejected []string
		for _, i := range st.Instances {
			if i.Rejected != nil && i.Rejected.Release == rel && i.Release != rel {
				rejected = append(rejected, fmt.Sprintf("%s: %s", i.ID, i.Rejected.Error))
			}
		}
		if len(rejected) > 0 {
			return fmt.Errorf("instances rejected %s:\n  %s", rel, strings.Join(rejected, "\n  "))
		}
		if st.Converged == n || time.Now().After(deadline) {
			fmt.Printf("%d/%d instances on %s\n", st.Converged, n, rel)
			if st.Converged < n && wait > 0 {
				return errors.New("not converged within --wait (see zrctl status)")
			}
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func diffCmd(args []string) error {
	f := newCtl("diff")
	path := f.fs.String("config", "", "new document file")
	to := f.fs.String("to", "", "new document: a stored release")
	from := f.fs.String("from", "", "old document: a stored release (default: active)")
	old := f.fs.String("old", "", "old document: a file (no etcd needed with --config)")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	offline := false
	for _, a := range args {
		if a == "--old" || strings.HasPrefix(a, "--old=") || a == "-old" || strings.HasPrefix(a, "-old=") {
			offline = true
		}
	}
	var err error
	if offline {
		_, err = f.parseOffline(args)
	} else {
		_, err = f.parse(args)
	}
	if err != nil {
		return err
	}
	defer f.close()
	if (*path == "") == (*to == "") {
		return errors.New("give exactly one of --config or --to")
	}
	var a, b []byte
	var fromName, toName string
	switch {
	case *old != "":
		if a, err = os.ReadFile(*old); err != nil {
			return err
		}
		fromName = *old
	default:
		m := f.manager()
		fromName = *from
		if fromName == "" {
			cur, _, err := m.Current(f.ctx)
			if err != nil {
				return err
			}
			fromName = cur.Release
		}
		if fromName != "" {
			if a, err = m.Document(f.ctx, fromName); err != nil {
				return err
			}
		}
	}
	if *path != "" {
		if b, err = os.ReadFile(*path); err != nil {
			return err
		}
		toName = *path
	} else {
		if offline {
			return errors.New("--to needs etcd; use --from instead of --old")
		}
		if b, err = f.manager().Document(f.ctx, *to); err != nil {
			return err
		}
		toName = *to
	}
	changes, err := release.Diff(a, b)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(changes)
	}
	fmt.Printf("--- %s\n+++ %s\n", orNone(fromName), toName)
	if len(changes) == 0 {
		fmt.Println("no changes")
	}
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
	return nil
}

func rollbackCmd(args []string) error {
	f := newCtl("rollback")
	note := f.fs.String("note", "", "note")
	wait := f.fs.Duration("wait", 0, "wait up to this long for every instance to load the release")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	to := ""
	if len(pos) > 1 {
		return errors.New("usage: zrctl rollback [RELEASE]")
	} else if len(pos) == 1 {
		to = pos[0]
	}
	a, err := f.manager().Rollback(f.ctx, to, f.username, *note)
	if err != nil {
		return err
	}
	fmt.Printf("active release is now %s (was %s)\n", a.Release, a.Previous)
	return waitConverged(f, a.Release, *wait)
}

func releasesCmd(args []string) error {
	f := newCtl("releases")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	list, err := f.manager().History(f.ctx)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(list)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "\tRELEASE\tPUBLISHED\tBY\tNOTE")
	for _, r := range list {
		mark := ""
		if r.Active {
			mark = "*"
		}
		at := ""
		if !r.PublishedAt.IsZero() {
			at = r.PublishedAt.Local().Format("2006-01-02 15:04:05")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", mark, r.ID, at, r.By, r.Note)
	}
	return w.Flush()
}

func statusCmd(args []string) error {
	f := newCtl("status")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	wait := f.fs.Duration("wait", 0, "wait up to this long for convergence")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	m := f.manager()
	st, err := m.Status(f.ctx)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(st)
	}
	if st.Active.Release == "" {
		fmt.Println("no active release")
	} else {
		fmt.Printf("active release %s (by %s at %s, previous %s)\n", st.Active.Release, orNone(st.Active.By),
			st.Active.At.Local().Format(time.RFC3339), orNone(st.Active.Previous))
	}
	now := time.Now()
	switches, err := ops.List(f.ctx, f.kv, *f.prefix, now)
	if err != nil {
		return err
	}
	fmt.Printf("%d switches in force\n", len(switches))
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "INSTANCE\tVERSION\tRELEASE\tSOURCE\tSWITCHES\tSECRETS\tHEARTBEAT\tNOTE")
	for _, i := range st.Instances {
		note := ""
		if i.Rejected != nil && i.Rejected.Release != i.Release {
			note = "rejected " + i.Rejected.Release + ": " + i.Rejected.Error
		}
		sw := fmt.Sprint(i.Switches)
		if i.SwitchesStale {
			sw += " (stale)"
		}
		secrets := ""
		if i.SecretsLoaded+i.SecretsFailed > 0 {
			secrets = fmt.Sprintf("%d ok/%d failed", i.SecretsLoaded, i.SecretsFailed)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s ago\t%s\n", i.ID, i.Version, orNone(i.Release), i.Source, sw, secrets,
			now.Sub(i.Updated).Round(time.Second), note)
	}
	_ = w.Flush()
	if st.Active.Release != "" {
		return waitConverged(f, st.Active.Release, *wait)
	}
	return nil
}

func switchCmd(args []string) error {
	if len(args) == 0 {
		usage()
	}
	switch args[0] {
	case "set":
		return switchSet(args[1:])
	case "list":
		return switchList(args[1:])
	case "delete":
		return switchDelete(args[1:])
	}
	usage()
	return nil
}

func switchSet(args []string) error {
	f := newCtl("switch set")
	var s ops.Switch
	f.fs.StringVar(&s.Scene, "scene", "", "scene scope")
	f.fs.StringVar(&s.Stage, "stage", "", "stage (pause_stage)")
	f.fs.StringVar(&s.Target, "target", "", "target")
	f.fs.StringVar(&s.Provider, "provider", "", "provider")
	f.fs.StringVar(&s.Model, "model", "", "upstream model glob (disable_model)")
	f.fs.StringVar(&s.Key, "key", "", "key alias (disable_key)")
	f.fs.Float64Var(&s.Factor, "factor", 0, "weight factor (scale_weight)")
	f.fs.BoolVar(&s.Exclusive, "exclusive", false, "force_target: no fallback to the scene's chain")
	failMode := f.fs.String("fail-mode", "", "fail_closed | fail_open (default by type)")
	f.fs.StringVar(&s.Reason, "reason", "", "why (required)")
	f.fs.StringVar(&s.Ticket, "ticket", "", "ticket reference")
	f.fs.StringVar(&s.ID, "id", "", "switch id (default generated)")
	ttl := f.fs.String("ttl", "2h", "lifetime, at most 168h; none for no expiry")
	force := f.fs.Bool("force", false, "set even if the active release does not know the references")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return fmt.Errorf("usage: zrctl switch set TYPE --reason TEXT ... (TYPE: %v)", ops.Types)
	}
	now := time.Now()
	s.Type, s.FailMode, s.By, s.CreatedAt = ops.Type(pos[0]), ops.FailMode(*failMode), f.username, now.UTC()
	if s.ID == "" {
		s.ID = ops.NewID(now)
	}
	if *ttl != "none" {
		d, err := time.ParseDuration(*ttl)
		if err != nil || d <= 0 {
			return fmt.Errorf("--ttl: want a duration like 30m or 2h, or none")
		}
		exp := now.Add(d).UTC()
		s.ExpiresAt = &exp
	} else {
		fmt.Fprintln(os.Stderr, "warning: this switch never expires; delete it when the incident is over")
	}
	if err := f.manager().SetSwitch(f.ctx, s, *force); err != nil {
		return err
	}
	exp := "never"
	if s.ExpiresAt != nil {
		exp = s.ExpiresAt.Local().Format(time.RFC3339)
	}
	fmt.Printf("switch %s set (%s, %s); expires %s\n", s.ID, s.Type, s.Mode(), exp)
	return nil
}

func switchList(args []string) error {
	f := newCtl("switch list")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	now := time.Now()
	list, err := ops.List(f.ctx, f.kv, *f.prefix, now)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(list)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTYPE\tSCOPE\tMODE\tEXPIRES IN\tBY\tREASON")
	for _, s := range list {
		exp := "never"
		if s.ExpiresAt != nil {
			exp = s.ExpiresAt.Sub(now).Round(time.Second).String()
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Type, scope(s), s.Mode(), exp, s.By, s.Reason)
	}
	return w.Flush()
}

func scope(s ops.Switch) string {
	var parts []string
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	add("scene", s.Scene)
	add("stage", s.Stage)
	add("target", s.Target)
	add("provider", s.Provider)
	add("key", s.Key)
	add("model", s.Model)
	if s.Factor != 0 {
		add("factor", fmt.Sprint(s.Factor))
	}
	if s.Exclusive {
		parts = append(parts, "exclusive")
	}
	return strings.Join(parts, " ")
}

func switchDelete(args []string) error {
	f := newCtl("switch delete")
	note := f.fs.String("note", "", "note")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl switch delete ID")
	}
	if err := f.manager().DeleteSwitch(f.ctx, pos[0], f.username, *note); err != nil {
		return err
	}
	fmt.Println("deleted", pos[0])
	return nil
}

func auditCmd(args []string) error {
	f := newCtl("audit")
	limit := f.fs.Int("limit", 50, "records to show")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	recs, err := f.manager().Audit(f.ctx, *limit)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(recs)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TIME\tBY\tACTION\tDETAIL\tNOTE")
	for _, r := range recs {
		detail := ""
		switch {
		case r.Release != "":
			detail = orNone(r.From) + " -> " + r.Release
		case r.Switch != nil:
			detail = r.Switch.ID + " " + string(r.Switch.Type) + " " + scope(*r.Switch)
		case r.SwitchID != "":
			detail = r.SwitchID
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.At.Local().Format("2006-01-02 15:04:05"), r.By, r.Action, detail, r.Note)
	}
	return w.Flush()
}
