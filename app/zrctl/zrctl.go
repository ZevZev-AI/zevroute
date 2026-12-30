// Package zrctl is the operator CLI. Like app/gateway it is a package so a
// build with private importers (pkg/importer) can reuse it:
//
//	import (
//		"github.com/ZevZev-AI/zevroute/app/zrctl"
//		_ "example.com/private/importers"
//	)
//
//	func main() { zrctl.Main() }
package zrctl

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/version"
)

func Main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "validate":
		err = validate(os.Args[2:])
	case "plan":
		err = plan(os.Args[2:])
	case "publish":
		err = publish(os.Args[2:])
	case "dialect":
		err = dialectCmd(os.Args[2:])
	case "secrets":
		err = secretsCmd(os.Args[2:])
	case "diff":
		err = diffCmd(os.Args[2:])
	case "rollback":
		err = rollbackCmd(os.Args[2:])
	case "releases":
		err = releasesCmd(os.Args[2:])
	case "status":
		err = statusCmd(os.Args[2:])
	case "switch":
		err = switchCmd(os.Args[2:])
	case "audit":
		err = auditCmd(os.Args[2:])
	case "provider":
		err = providerCmd(os.Args[2:])
	case "import":
		err = importCmd(os.Args[2:])
	case "replay":
		err = replayCmd(os.Args[2:])
	case "plugin":
		err = pluginCmd(os.Args[2:])
	case "version":
		fmt.Printf("zrctl %s (schema_version %d)\n", version.String(), config.SchemaVersion)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "zrctl:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  zrctl validate --config FILE
  zrctl plan --config FILE --scene NAME [--model M] [--caller C] [--modalities text,image] [--stream] [--json] [--native k=v,...] [--request-id ID]
             [--at RFC3339] [--factor t=0.1,...] [--open t,...] [--switches-from ENDPOINTS]
  zrctl publish --config FILE --release ID [--note TEXT] [--wait 30s] [--allow-missing-secrets] [--skip-instance-check]
  zrctl diff (--config FILE | --to RELEASE) [--from RELEASE|--old FILE] [--json]
  zrctl rollback [RELEASE] [--note TEXT] [--wait 30s]
  zrctl releases [--json]
  zrctl status [--wait 30s] [--json]
  zrctl switch set TYPE --reason TEXT [--scene S] [--stage S] [--target T] [--provider P] [--key ALIAS] [--model GLOB]
                        [--factor F] [--exclusive] [--fail-mode fail_open|fail_closed] [--ttl 2h|none] [--ticket T] [--id ID] [--force]
       TYPE: disable_target | disable_provider | disable_model | pause_stage | force_target | scale_weight | disable_key
  zrctl switch list [--json]
  zrctl switch delete ID [--note TEXT]
  zrctl audit [--limit 50] [--json]
  zrctl provider add NAME --base-url URL [--models m1,m2] [--dialect openai|--dialect-file F] [--keys-stdin|--keys-from-env V1,V2]
                          [--tags a,b] [--priority N] [--weight N] [--fault-domain D] [--dialect-vars k=v] [--dry-run]
  zrctl provider test NAME [--targets t1,t2] [--items auth,chat,stream,json,tools,image,audio,video,native,invalid,latency,embed] [--via ADMIN_URL]
  zrctl provider models NAME [--add m1,m2 | --add-new] [--force] [--via ADMIN_URL] [--dry-run] [--json]
  zrctl provider promote NAME --to canary|enabled [--force] [--dry-run]
  zrctl provider disable NAME | remove NAME [--delete-secrets] | list
  zrctl dialect list
  zrctl dialect render --config FILE --target NAME [--body FILE|-] [--stream] [--scene S] [--native k=v,...]
  zrctl import --from NAME --input FILE [--out release.yaml] [--report import-report.md] [--opt k=v ...] [--allow-unsupported] | --list
  zrctl replay --config FILE --log FILE [--from NAME] [--min-rate 1.0] [--report mismatches.jsonl]
  zrctl plugin push FILE.wasm [--name N]            store a WebAssembly plugin in etcd, print its sha256
  zrctl plugin inspect FILE.wasm [--memory-mib N]   load locally, list exported hooks
  zrctl plugin run FILE.wasm HOOK < input.json      call one hook locally
  zrctl secrets init --etcd ENDPOINTS --out KEYFILE [--if-missing]
  zrctl secrets put ID --etcd ENDPOINTS [--from-env VAR] < value
  zrctl secrets list --etcd ENDPOINTS [--json]
  zrctl secrets delete ID --etcd ENDPOINTS [--force]
  zrctl secrets rotate --etcd ENDPOINTS --out NEWKEYFILE   (registers a standby key)
  zrctl secrets activate KID --etcd ENDPOINTS
  zrctl secrets reseal --etcd ENDPOINTS --key OLDKEYFILE[,...]
  zrctl version                                     print the CLI version and the schema_version it understands
  Commands that talk to etcd take --etcd ENDPOINTS (default $ZEVROUTE_ETCD) and --prefix (default /zevroute/v1).`)
	os.Exit(2)
}

func load(path string) (*config.Snapshot, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	snap, err := config.Load(data, "local", 0, "file")
	return snap, data, err
}

func validate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	path := fs.String("config", "", "configuration file")
	_ = fs.Parse(args)
	snap, _, err := load(*path)
	if err != nil {
		return err
	}
	fmt.Printf("ok: %d providers, %d targets, %d scenes\n", len(snap.Providers), len(snap.Targets), len(snap.Scenes))
	return nil
}

func plan(args []string) error {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	path := fs.String("config", "", "configuration file")
	scene := fs.String("scene", "", "scene")
	model := fs.String("model", "", "logical model")
	caller := fs.String("caller", "", "caller")
	mods := fs.String("modalities", "text", "comma-separated modalities")
	stream := fs.Bool("stream", false, "streaming request")
	jsonOut := fs.Bool("json", false, "structured output requested")
	native := fs.String("native", "", "native params k=v,...")
	reqID := fs.String("request-id", "simulated-request", "request id (bucketing)")
	routeKey := fs.String("route-key", "", "route key")
	at := fs.String("at", "", "simulate this time (RFC 3339) for schedules")
	factors := fs.String("factor", "", "simulate adaptive share factors: target=0.1,...")
	open := fs.String("open", "", "simulate open breakers: target,...")
	liveSwitches := fs.String("switches-from", "", "include the switches currently set in this etcd (endpoints)")
	switchPrefix := fs.String("prefix", "/zevroute/v1", "key prefix for --switches-from")
	_ = fs.Parse(args)
	now := time.Now()
	if *at != "" {
		t, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return fmt.Errorf("--at: %w", err)
		}
		now = t
	}
	h := simHealth{open: map[string]bool{}, factor: map[string]float64{}}
	for _, name := range strings.Split(*open, ",") {
		if name = strings.TrimSpace(name); name != "" {
			h.open[name] = true
		}
	}
	for _, kv := range strings.Split(*factors, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f < 0 || f > 1 {
				return fmt.Errorf("--factor %s: want a number in [0, 1]", kv)
			}
			h.factor[k] = f
		}
	}
	snap, _, err := load(*path)
	if err != nil {
		return err
	}
	sc := snap.Scenes[*scene]
	if sc == nil {
		return fmt.Errorf("unknown scene %q", *scene)
	}
	f := request.Features{
		Op: sc.Operation, Model: request.NormalizeModel(*model), Caller: *caller, Scene: *scene, RequestID: *reqID, RouteKey: *routeKey,
		Modalities: map[string]bool{}, Stream: *stream, JSON: *jsonOut, Native: map[string]string{},
	}
	for _, m := range strings.Split(*mods, ",") {
		if m = strings.TrimSpace(m); m != "" {
			f.Modalities[m] = true
		}
	}
	for _, kv := range strings.Split(*native, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			f.Native[k] = v
		}
	}
	penv := planner.Env{Health: h, Targets: snap.Targets}
	if *liveSwitches != "" {
		cli, err := etcdClient(*liveSwitches)
		if err != nil {
			return err
		}
		defer cli.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		list, err := ops.List(ctx, kv.Etcd{Client: cli}, *switchPrefix, now)
		if err != nil {
			return err
		}
		penv.Switches = ops.NewView(list, false)
	}
	p := planner.BuildEnv(sc, f, penv, now)
	fmt.Printf("scene %s  rule=%q  variant=%q  schedules=%v  budget=%s  priority=%s  replay=%s\n", sc.Name, p.Rule, p.Variant, p.Schedules, p.Budget, p.Priority, p.Replay)
	if len(p.Switches) > 0 {
		fmt.Printf("  switches applied: %s\n", strings.Join(p.Switches, ", "))
	}
	for _, st := range p.Stages {
		fmt.Printf("  stage %-14s pick=%-8s guarantee=%s attempt_timeout=%s\n", st.Stage.Spec.Name, st.Stage.Pick, st.Stage.Guarantee, st.Stage.AttemptTimeout)
		if st.SkipAll {
			note := "lane default skip"
			if st.SkipNote == "switch_paused" {
				note = "paused by a switch"
			}
			fmt.Printf("    (no attempt: %s)\n", note)
		}
		for i, a := range st.Order {
			fmt.Printf("    %d. %s  (%s/%s)\n", i+1, a.Target.Name, a.Target.Provider.Name, a.Target.Model)
		}
		for _, s := range st.Skipped {
			fmt.Printf("    - skip %s: %s\n", s.Target, s.Reason)
		}
		for _, s := range st.Spills {
			share := ""
			if s.Weight > 0 {
				share = fmt.Sprintf(" share %d", s.Weight)
			}
			fmt.Printf("    ~ spill %s -> %s (hop %d)%s\n", s.From, s.To, s.Hop, share)
		}
	}
	return nil
}

// simHealth lets plan simulate breaker states.
type simHealth struct {
	open   map[string]bool
	factor map[string]float64
}

func (h simHealth) Allowed(t *config.CTarget, _ string, _ time.Time) bool { return !h.open[t.Name] }

func (h simHealth) Factor(t *config.CTarget, _ string, _ time.Time) float64 {
	if f, ok := h.factor[t.Name]; ok {
		return f
	}
	return 1
}
