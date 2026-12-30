// Package gateway is the zevroute command: the data plane (serve) and the
// console. It is a package rather than package main so that a build adding
// private extensions (ingress codecs, importers) can reuse it:
//
//	import (
//		"github.com/ZevZev-AI/zevroute/app/gateway"
//		_ "example.com/private/codecs" // registers with pkg/ingress
//	)
//
//	func main() { gateway.Main() }
package gateway

import (
	_ "time/tzdata" // schedules name IANA zones; distroless images have no zoneinfo

	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/internal/admission"
	"github.com/ZevZev-AI/zevroute/internal/breaker"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/ctxcache"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/executor"
	"github.com/ZevZev-AI/zevroute/internal/instance"
	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	zotel "github.com/ZevZev-AI/zevroute/internal/otel"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/plugin"
	"github.com/ZevZev-AI/zevroute/internal/preprocess"
	"github.com/ZevZev-AI/zevroute/internal/secrets"
	"github.com/ZevZev-AI/zevroute/internal/server"
	"github.com/ZevZev-AI/zevroute/internal/shadow"
	"github.com/ZevZev-AI/zevroute/internal/spool"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/store"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	zusage "github.com/ZevZev-AI/zevroute/internal/usage"
	"github.com/ZevZev-AI/zevroute/internal/version"
	"github.com/ZevZev-AI/zevroute/pkg/ingress"
)

func Main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "serve", "shadow-worker":
		if err := serve(os.Args[1], os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "zevroute:", err)
			os.Exit(1)
		}
	case "console":
		if err := consoleCmd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "zevroute:", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(version.String())
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: zevroute serve [--with-console] [flags] | zevroute shadow-worker --shadow-sink URL [flags] | zevroute console [flags] | zevroute version")
	os.Exit(2)
}

type callersFile struct {
	Callers []struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	} `json:"callers"`
}

func loadCallers(path string) ([]server.Caller, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f callersFile
	if err := yaml.UnmarshalStrict(data, &f); err != nil {
		return nil, err
	}
	var out []server.Caller
	for _, c := range f.Callers {
		if c.Name == "" {
			return nil, errors.New("caller name is required")
		}
		tok, err := credential.ResolveRef(c.Token)
		if err != nil {
			return nil, fmt.Errorf("caller %q: token %s unavailable", c.Name, c.Token)
		}
		if len(tok) < 16 {
			return nil, fmt.Errorf("caller %q: token must be at least 16 characters", c.Name)
		}
		out = append(out, server.Caller{Name: c.Name, Token: tok})
	}
	if len(out) == 0 {
		return nil, errors.New("no callers configured")
	}
	return out, nil
}

// serve runs the data plane (role "serve") or a durable shadow worker (role
// "shadow-worker"). Both load releases, secrets and switches the same way;
// the worker has no API listener and runs jobs from --shadow-sink.
func serve(role string, args []string) error {
	worker := role == "shadow-worker"
	fs := flag.NewFlagSet(role, flag.ExitOnError)
	listen := fs.String("listen", ":8080", "API listen address")
	adminListen := fs.String("admin-listen", "127.0.0.1:9090", "admin (metrics/traces) listen address")
	etcdEndpoints := fs.String("etcd", "", "comma-separated etcd endpoints (empty: file mode)")
	etcdPrefix := fs.String("etcd-prefix", "/zevroute/v1", "etcd key prefix")
	etcdCA := fs.String("etcd-cacert", "", "etcd CA certificate")
	etcdCert := fs.String("etcd-cert", "", "etcd client certificate")
	etcdKey := fs.String("etcd-key", "", "etcd client key")
	lkgPath := fs.String("lkg", "", "last-known-good file (default: none)")
	pluginCache := fs.String("plugin-cache", "", "directory for fetched WebAssembly plugins (default: plugins/ next to --lkg)")
	bootstrap := fs.String("config", "", "bootstrap/file-mode configuration")
	callersPath := fs.String("callers", "", "callers file (required)")
	maxInflight := fs.Int("max-inflight", 512, "instance concurrency limit")
	drainTimeout := fs.Duration("drain-timeout", 5*time.Minute, "time allowed for accepted requests on shutdown")
	redisURL := fs.String("redis", "", "shared StateStore: redis:// or rediss:// URL, or env://VAR holding it (empty: process-local state)")
	redisPrefix := fs.String("redis-prefix", "zevroute:", "key prefix in the shared StateStore")
	secretsKey := fs.String("secrets-key", "", "comma-separated private key files for secret:// credentials (needs --etcd)")
	instanceID := fs.String("instance-id", "", "id in the instance registry (default hostname-random)")
	advertiseAdmin := fs.String("advertise-admin", "", "admin address other components should use (default --admin-listen)")
	switchStale := fs.Duration("switch-stale-after", 60*time.Second, "after this long without reaching etcd, fail_open switches stop applying")
	shadowWorkers := fs.Int("shadow-workers", 8, "concurrent shadow calls (inline queue in serve; stream consumers in shadow-worker)")
	shadowQueue := fs.Int("shadow-queue", 1000, "inline shadow queue size; a full queue drops samples")
	shadowSink := fs.String("shadow-sink", "", "durable shadow queue: redis:// URL or env://VAR (serve: where durable rules enqueue; shadow-worker: required)")
	shadowStream := fs.String("shadow-stream", "zevroute:shadow", "stream name in --shadow-sink")
	shadowGroup := fs.String("shadow-group", "zevroute-shadow", "consumer group (shadow-worker)")
	modeFlag := fs.String("mode", "normal", "normal; plan-only (record the routing plan, call no upstream); mirror (call upstreams, return only the outcome) — for migration checks")
	otelEndpoint := fs.String("otel-endpoint", "", "OTLP/HTTP collector URL for OpenTelemetry traces, e.g. http://otel-collector:4318 (empty: off)")
	otelSample := fs.Float64("otel-sample", 1, "share of root requests traced, (0, 1]; a sampled caller trace context is always followed")
	otelHeaders := fs.String("otel-headers", "", "comma-separated k=v headers for the collector; a value may be env://VAR")
	usageLog := fs.Bool("usage-log", false, "write one usage event per upstream attempt to the log (tokens and outcome, no content)")
	usageWebhook := fs.String("usage-webhook", "", "POST batches of usage events ({\"events\": [...]}) to this URL (empty: off)")
	usageHeaders := fs.String("usage-webhook-headers", "", "comma-separated k=v headers for --usage-webhook; a value may be env://VAR")
	usageQueue := fs.Int("usage-queue", 10000, "usage events buffered per sink; a full queue drops events (counted)")
	spoolDir := fs.String("media-spool-dir", "", "where downloaded media past stream_over_bytes waits on disk while it streams upstream (default: spool/ next to --lkg, else the temp dir); off keeps all media in memory")
	spoolMax := fs.String("media-spool-max", "4GiB", "disk budget of the media spool; a request that would exceed it fails preprocessing (preprocess_failed)")
	var withConsole *bool
	var co consoleFlags
	if !worker {
		withConsole = fs.Bool("with-console", false, "also serve the Console in this process (small deployments; needs --etcd and --console-users)")
		co = addConsoleFlags(fs, "console-")
	}
	_ = fs.Parse(args)

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	mode, err := server.ParseMode(*modeFlag)
	if err != nil {
		return err
	}
	if *callersPath == "" && !worker {
		return errors.New("--callers is required")
	}
	if worker && *shadowSink == "" {
		return errors.New("shadow-worker needs --shadow-sink")
	}
	if *secretsKey != "" && *etcdEndpoints == "" {
		return errors.New("--secrets-key needs --etcd")
	}
	consoleOn := withConsole != nil && *withConsole
	if consoleOn && (*etcdEndpoints == "" || *co.users == "") {
		return errors.New("--with-console needs --etcd and --console-users")
	}
	var callers []server.Caller
	if !worker {
		if callers, err = loadCallers(*callersPath); err != nil {
			return fmt.Errorf("callers: %w", err)
		}
	}

	metrics := telemetry.NewMetrics()
	breakers := breaker.NewRegistry()
	var stateStore state.Store = state.NewLocal()
	if *redisURL != "" {
		url := *redisURL
		if name, ok := strings.CutPrefix(url, "env://"); ok {
			url = os.Getenv(name)
			if url == "" {
				return fmt.Errorf("--redis: %s is empty", name)
			}
		}
		rs, err := state.OpenRedis(url, state.RedisOptions{Prefix: *redisPrefix})
		if err != nil {
			return fmt.Errorf("--redis: %w", err)
		}
		defer rs.Close()
		onErr := func(op string, err error) {
			metrics.StateErrors.WithLabelValues(op).Inc()
		}
		rs.OnError = onErr
		pctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := rs.Ping(pctx); err != nil {
			// Not fatal: quotas fail closed and shared breakers fail open
			// until the store is reachable.
			log.Warn("shared state store unreachable at startup", "error", err)
		}
		cancel()
		breakers.UseShared(rs, breaker.SharedOptions{OnError: onErr})
		stateStore = rs
	}
	keys := credential.NewPools()
	var secretStore *secrets.Store
	var switches *ops.Watcher
	var keyGuard *credential.Guard
	var registrar *instance.Registrar
	kick := make(chan struct{}, 1)
	kickRegistrar := func() {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
	var lastReject atomic.Pointer[instance.Rejection]
	if *pluginCache == "" && *lkgPath != "" {
		*pluginCache = filepath.Join(filepath.Dir(*lkgPath), "plugins")
	}
	plugins := &plugin.Host{Prefix: *etcdPrefix, CacheDir: *pluginCache, Metrics: metrics, Log: log}
	loader := &store.Loader{
		Prepare: plugins.Prepare,
		Prefix:  *etcdPrefix, LKGPath: *lkgPath, Bootstrap: *bootstrap, Log: log,
		OnLoad: func(s *config.Snapshot) {
			metrics.ReleaseInfo.Reset()
			metrics.ReleaseInfo.WithLabelValues(s.Release, s.Source).Set(1)
			warnMissingSecrets(log, s, secretStore)
			kickRegistrar()
			if *redisURL == "" {
				for name, p := range s.Providers {
					if p.Breaker.State == "shared" {
						log.Warn("breaker state: shared needs --redis; using a local breaker", "provider", name)
					}
				}
			}
		},
		OnReject: func(rel string, err error) {
			metrics.ConfigRejects.Inc()
			lastReject.Store(&instance.Rejection{Release: rel, Error: err.Error(), At: time.Now().UTC()})
			kickRegistrar()
		},
	}
	var cli *clientv3.Client
	if *etcdEndpoints != "" {
		if cli, err = etcdClient(*etcdEndpoints, *etcdCA, *etcdCert, *etcdKey); err != nil {
			return err
		}
		defer cli.Close()
		loader.KV = store.EtcdKV{Client: cli}
		plugins.Get = kv.Etcd{Client: cli}.Get
		if *secretsKey != "" {
			ring, err := secrets.LoadKeyring(strings.Split(*secretsKey, ",")...)
			if err != nil {
				return fmt.Errorf("--secrets-key: %w", err)
			}
			secretStore = &secrets.Store{
				Source: kv.Etcd{Client: cli}, Prefix: *etcdPrefix, Ring: ring, Log: log,
				OnChange: func(loaded, failed int) {
					metrics.Secrets.WithLabelValues("loaded").Set(float64(loaded))
					metrics.Secrets.WithLabelValues("failed").Set(float64(failed))
				},
			}
			keys.Secrets = secretStore
		}
		switches = &ops.Watcher{
			Source: kv.Etcd{Client: cli}, Prefix: *etcdPrefix, StaleAfter: *switchStale, Log: log,
			OnChange: func(n int) { metrics.Switches.Set(float64(n)) },
		}
		id := *instanceID
		if id == "" {
			id = instance.NewID()
		}
		keyGuard = newKeyGuard(cli, *etcdPrefix, "zevroute/"+id, switches, metrics, log)
		keys.Disabled = keyGuard.Disabled
		adminAddr := *advertiseAdmin
		if adminAddr == "" {
			adminAddr = *adminListen
		}
		started := time.Now().UTC()
		registrar = &instance.Registrar{
			Store: kv.Etcd{Client: cli}, Prefix: *etcdPrefix, Log: log, Kick: kick,
			Info: func() instance.Info {
				info := instance.Info{ID: id, Version: version.String(), Role: role, Admin: adminAddr, Started: started,
					SchemaVersions: []int{config.SchemaVersion}, Rejected: lastReject.Load()}
				if s := loader.Current(); s != nil {
					info.Release, info.Source = s.Release, s.Source
				}
				info.Switches, _, info.SwitchesStale = switches.Status()
				if secretStore != nil {
					loaded, failed := secretStore.Status()
					info.SecretsLoaded, info.SecretsFailed = loaded, len(failed)
				}
				return info
			},
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if secretStore != nil {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		rev, err := secretStore.Sync(sctx)
		cancel()
		if err != nil {
			// secret:// credentials stay unavailable until the watch resyncs.
			log.Error("secret store unreachable at startup", "error", err)
		} else {
			loaded, failed := secretStore.Status()
			log.Info("secrets loaded", "loaded", loaded, "failed", len(failed))
			for id, reason := range failed {
				log.Warn("secret cannot be opened", "id", id, "reason", reason)
			}
		}
		go secretStore.Run(ctx, rev)
	}
	if switches != nil {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		rev, err := switches.Sync(sctx)
		cancel()
		if err != nil {
			log.Error("switch store unreachable at startup", "error", err)
		}
		go switches.Run(ctx, rev)
		go func() {
			// Expose staleness so fail_open switches dropping out is visible.
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				_, _, stale := switches.Status()
				v := 0.0
				if stale {
					v = 1
				}
				metrics.SwitchesStale.Set(v)
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	if err := loader.Start(ctx); err != nil {
		log.Error("no configuration at startup; not ready", "error", err)
	}
	go loader.Run(ctx)
	regDone := make(chan struct{})
	if registrar != nil {
		go func() { registrar.Run(ctx); close(regDone) }()
	} else {
		close(regDone)
	}

	client := dialect.NewClient()
	client.Plugins = plugins
	mediaSpool, err := openSpool(*spoolDir, *spoolMax, *lkgPath, log)
	if err != nil {
		return err
	}
	client.Spool = mediaSpool
	adm := admission.New(*maxInflight)
	srv := &server.Server{
		Mode:      mode,
		Callers:   callers,
		Snapshot:  loader.Current,
		Admission: adm,
		Executor: &executor.Executor{
			Client: client, Breakers: breakers, Keys: keys, KeyGuard: keyGuard,
			State: stateStore, Metrics: metrics, Now: time.Now,
		},
		Metrics: metrics,
		Traces:  telemetry.NewRing(10000),
		Log:     log,
		Now:     time.Now,
	}
	if switches != nil {
		srv.Executor.Switches = func() planner.Switches { return switches.Current() }
	}
	if !worker {
		var sinks []zusage.Sink
		if *usageLog {
			sinks = append(sinks, zusage.LogSink{Log: log})
		}
		if *usageWebhook != "" {
			headers, err := parseHeaders(*usageHeaders)
			if err != nil {
				return fmt.Errorf("--usage-webhook-headers: %w", err)
			}
			if u, err := url.Parse(*usageWebhook); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("--usage-webhook must be an http(s) URL")
			}
			sinks = append(sinks, zusage.WebhookSink{URL: *usageWebhook, Headers: headers, Client: &http.Client{Timeout: 10 * time.Second}})
		}
		if len(sinks) > 0 {
			ud := zusage.New(zusage.Options{Queue: *usageQueue, Metrics: metrics}, sinks...)
			defer func() {
				fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ud.Close(fctx)
			}()
			srv.Executor.Usage = ud
		}
	}
	if *otelEndpoint != "" && !worker {
		headers, err := parseHeaders(*otelHeaders)
		if err != nil {
			return fmt.Errorf("--otel-headers: %w", err)
		}
		host, _ := os.Hostname()
		exp, err := zotel.New(context.Background(), zotel.Options{Endpoint: *otelEndpoint, Headers: headers, SampleRatio: *otelSample, Version: version.String(), Instance: host})
		if err != nil {
			return fmt.Errorf("--otel-endpoint: %w", err)
		}
		defer func() {
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exp.Shutdown(fctx)
		}()
		srv.Tracing = exp
	}
	if kvStore, ok := stateStore.(state.KV); ok {
		// With --redis the registry is shared: one cache per prompt for the
		// whole cluster rather than one per instance.
		srv.Executor.Cache = &ctxcache.Manager{KV: kvStore, Client: srv.Executor.Client, Metrics: metrics, Log: log}
	}
	srv.Executor.Preprocess = &preprocess.Registry{
		Resolve: func(ref string) (string, error) { return keys.Resolve(ref, time.Now()) },
		Metrics: metrics,
		Spool:   mediaSpool,
	}
	runner := &shadow.Runner{
		Client: srv.Executor.Client, Keys: keys, State: stateStore, Snapshot: loader.Current, Switches: srv.Executor.Switches,
		Metrics: metrics, Traces: telemetry.NewRing(2000), Log: log, Now: time.Now,
	}
	var stream *shadow.RedisStream
	if *shadowSink != "" {
		url := *shadowSink
		if name, ok := strings.CutPrefix(url, "env://"); ok {
			if url = os.Getenv(name); url == "" {
				return fmt.Errorf("--shadow-sink: %s is empty", name)
			}
		}
		if stream, err = shadow.OpenRedisStream(url, *shadowStream); err != nil {
			return fmt.Errorf("--shadow-sink: %w", err)
		}
		defer stream.Close()
	}
	srv.Shadow = &shadow.Dispatcher{Runner: runner}
	if stream != nil {
		srv.Shadow.Sink = stream
	}
	admin := &http.Server{Addr: *adminListen, Handler: srv.AdminHandler(), ReadHeaderTimeout: 10 * time.Second}
	errs := make(chan error, 3)
	var consoleSrv *http.Server
	if consoleOn {
		// The Console talks to etcd and to gateways' admin APIs exactly as
		// a separate process would; it only shares the etcd client.
		if consoleSrv, err = startConsole(co, cli, *etcdPrefix, log, errs); err != nil {
			return fmt.Errorf("--console-%w", err)
		}
	}
	go func() { errs <- admin.ListenAndServe() }()
	var api *http.Server
	if worker {
		consumer := *instanceID
		if consumer == "" {
			consumer = instance.NewID()
		}
		go func() {
			errs <- stream.Consume(ctx, *shadowGroup, consumer, *shadowWorkers, func(ctx context.Context, job shadow.Job) { runner.Run(ctx, job) })
		}()
		log.Info("zevroute shadow-worker started", "version", version.String(), "admin", *adminListen, "stream", *shadowStream, "group", *shadowGroup, "workers", *shadowWorkers)
	} else {
		srv.Shadow.Inline = shadow.StartInline(ctx, runner, *shadowQueue, *shadowWorkers)
		api = &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
		go func() { errs <- api.ListenAndServe() }()
		log.Info("zevroute started", "version", version.String(), "listen", *listen, "admin", *adminListen, "mode", *modeFlag, "ingress_codecs", ingress.Names())
	}

	select {
	case err := <-errs:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	log.Info("draining", "timeout", drainTimeout.String())
	adm.Drain()
	sctx, cancel := context.WithTimeout(context.Background(), *drainTimeout)
	defer cancel()
	if api != nil {
		_ = api.Shutdown(sctx)
	}
	if consoleSrv != nil {
		_ = consoleSrv.Shutdown(sctx)
	}
	_ = admin.Shutdown(sctx)
	stop() // deregister from the instance registry
	select {
	case <-regDone:
	case <-time.After(3 * time.Second):
	}
	return nil
}

// parseHeaders reads k=v,k2=v2; a value env://VAR is read from the
// environment.
func parseHeaders(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if kv = strings.TrimSpace(kv); kv == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("want k=v, got %q", kv)
		}
		if name, isEnv := strings.CutPrefix(v, "env://"); isEnv {
			if v = os.Getenv(name); v == "" {
				return nil, fmt.Errorf("%s is empty", name)
			}
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}

func etcdTLS(ca, cert, key string) (*tls.Config, error) {
	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("etcd-cacert: no certificates")
	}
	cfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

// warnMissingSecrets logs secret:// references the gateway cannot resolve.
func warnMissingSecrets(log *slog.Logger, s *config.Snapshot, st *secrets.Store) {
	for name, p := range s.Providers {
		for _, c := range p.Spec.Credentials {
			id, ok := strings.CutPrefix(c.Ref, "secret://")
			if !ok {
				continue
			}
			if st == nil {
				log.Warn("secret:// credential needs --etcd and --secrets-key", "provider", name, "secret", id)
			} else if _, found := st.Lookup(id); !found {
				log.Warn("secret not available", "provider", name, "secret", id)
			}
		}
	}
}

// openSpool opens the media spool. An unwritable default directory turns
// spooling off with a warning (media then stays in memory); an explicit
// directory must work.
func openSpool(dir, max, lkg string, log *slog.Logger) (*spool.Spool, error) {
	if dir == "off" {
		return nil, nil
	}
	var limit config.ByteSize
	if n, err := strconv.ParseInt(max, 10, 64); err == nil {
		limit = config.ByteSize(n)
	} else if err := limit.UnmarshalJSON([]byte(strconv.Quote(max))); err != nil {
		return nil, fmt.Errorf("--media-spool-max: %w", err)
	}
	explicit := dir != ""
	if !explicit {
		dir = filepath.Join(os.TempDir(), "zevroute-spool")
		if lkg != "" {
			dir = filepath.Join(filepath.Dir(lkg), "spool")
		}
	}
	sp, err := spool.New(dir, int64(limit))
	if err != nil {
		if explicit {
			return nil, fmt.Errorf("--media-spool-dir: %w", err)
		}
		log.Warn("media spool unavailable; large media stays in memory", "dir", dir, "error", err)
		return nil, nil
	}
	return sp, nil
}
