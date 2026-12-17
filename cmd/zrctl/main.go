// Command zrctl is the operator CLI. M1 ships validate, plan and publish;
// diff, rollback, switch, provider and secrets arrive in M2.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/store"
)

func main() {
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
  zrctl publish --etcd ENDPOINTS --config FILE --release ID [--prefix /zevroute/v1] [--note TEXT]`)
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
	_ = fs.Parse(args)
	snap, _, err := load(*path)
	if err != nil {
		return err
	}
	sc := snap.Scenes[*scene]
	if sc == nil {
		return fmt.Errorf("unknown scene %q", *scene)
	}
	f := request.Features{
		Model: request.NormalizeModel(*model), Caller: *caller, Scene: *scene, RequestID: *reqID, RouteKey: *routeKey,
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
	p := planner.Build(sc, f, nil, time.Now())
	fmt.Printf("scene %s  rule=%q  budget=%s  priority=%s  replay=%s\n", sc.Name, p.Rule, p.Budget, p.Priority, p.Replay)
	for _, st := range p.Stages {
		fmt.Printf("  stage %-14s pick=%-8s guarantee=%s attempt_timeout=%s\n", st.Stage.Spec.Name, st.Stage.Pick, st.Stage.Guarantee, st.Stage.AttemptTimeout)
		if st.SkipAll {
			fmt.Println("    (no attempt: lane default skip)")
		}
		for i, a := range st.Order {
			fmt.Printf("    %d. %s  (%s/%s)\n", i+1, a.Target.Name, a.Target.Provider.Name, a.Target.Model)
		}
		for _, s := range st.Skipped {
			fmt.Printf("    - skip %s: %s\n", s.Target, s.Reason)
		}
	}
	return nil
}

func publish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	endpoints := fs.String("etcd", "", "etcd endpoints")
	prefix := fs.String("prefix", "/zevroute/v1", "key prefix")
	path := fs.String("config", "", "configuration file")
	release := fs.String("release", "", "release id")
	note := fs.String("note", "", "note")
	_ = fs.Parse(args)
	if *release == "" || strings.ContainsAny(*release, "/ ") {
		return errors.New("--release is required and must not contain '/' or spaces")
	}
	if _, _, err := load(*path); err != nil {
		return err
	}
	data, _ := os.ReadFile(*path)
	cli, err := clientv3.New(clientv3.Config{Endpoints: strings.Split(*endpoints, ","), DialTimeout: 5 * time.Second})
	if err != nil {
		return err
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	releaseKey := *prefix + store.ReleasesPrefix + *release
	activeKey := *prefix + store.ActiveKey
	cur, err := cli.Get(ctx, activeKey)
	if err != nil {
		return err
	}
	var expected int64
	if len(cur.Kvs) > 0 {
		expected = cur.Kvs[0].ModRevision
	}
	user := os.Getenv("USER")
	active, _ := json.Marshal(store.Active{Release: *release, By: user, At: time.Now().UTC(), Note: *note})
	res, err := cli.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(activeKey), "=", expected),
			clientv3.Compare(clientv3.CreateRevision(releaseKey), "=", 0)).
		Then(clientv3.OpPut(releaseKey, string(data)), clientv3.OpPut(activeKey, string(active))).
		Commit()
	if err != nil {
		return err
	}
	if !res.Succeeded {
		return errors.New("conflict: the active release changed concurrently or this release id already exists")
	}
	fmt.Printf("published %s at revision %d\n", *release, res.Header.Revision)
	return nil
}
