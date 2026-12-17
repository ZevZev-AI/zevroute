package gateway

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/ZevZev-AI/zevroute/internal/console"
	"github.com/ZevZev-AI/zevroute/internal/kv"
)

func consoleCmd(args []string) error {
	fs := flag.NewFlagSet("console", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:9300", "listen address")
	etcdEndpoints := fs.String("etcd", "", "comma-separated etcd endpoints (required)")
	etcdPrefix := fs.String("etcd-prefix", "/zevroute/v1", "etcd key prefix")
	etcdCA := fs.String("etcd-cacert", "", "etcd CA certificate")
	etcdCert := fs.String("etcd-cert", "", "etcd client certificate")
	etcdKey := fs.String("etcd-key", "", "etcd client key")
	usersPath := fs.String("users", "", "users file: users: [{name, role: viewer|operator|admin, token: env://VAR}] (required)")
	tlsCert := fs.String("tls-cert", "", "serve HTTPS with this certificate")
	tlsKey := fs.String("tls-key", "", "key for --tls-cert")
	promURL := fs.String("prometheus", "", "Prometheus HTTP API base URL for Dashboard time series (optional), e.g. http://prometheus:9090")
	_ = fs.Parse(args)

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if *etcdEndpoints == "" || *usersPath == "" {
		return errors.New("--etcd and --users are required")
	}
	data, err := os.ReadFile(*usersPath)
	if err != nil {
		return err
	}
	users, err := console.LoadUsers(data)
	if err != nil {
		return fmt.Errorf("--users: %w", err)
	}
	if *tlsCert == "" {
		if host, _, err := net.SplitHostPort(*listen); err == nil {
			if ip := net.ParseIP(host); host == "" || (ip != nil && !ip.IsLoopback()) {
				log.Warn("console serves plain HTTP on a non-loopback address; tokens and new API keys travel unencrypted. Use --tls-cert or a TLS proxy.")
			}
		}
	}
	cfg := clientv3.Config{Endpoints: strings.Split(*etcdEndpoints, ","), DialTimeout: 5 * time.Second}
	if *etcdCA != "" {
		tlsCfg, err := etcdTLS(*etcdCA, *etcdCert, *etcdKey)
		if err != nil {
			return err
		}
		cfg.TLS = tlsCfg
	}
	cli, err := clientv3.New(cfg)
	if err != nil {
		return fmt.Errorf("etcd: %w", err)
	}
	defer cli.Close()

	srv := &console.Server{Store: kv.Etcd{Client: cli}, Prefix: *etcdPrefix, Users: users, Log: log}
	if *promURL != "" {
		srv.Prom = &console.Prometheus{URL: *promURL}
	}
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	errs := make(chan error, 1)
	go func() {
		if *tlsCert != "" {
			errs <- hs.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			errs <- hs.ListenAndServe()
		}
	}()
	log.Info("zevroute console started", "version", Version, "listen", *listen, "users", len(users), "prometheus", *promURL != "")
	select {
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}
