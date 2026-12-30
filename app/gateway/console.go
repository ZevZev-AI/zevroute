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
	"github.com/ZevZev-AI/zevroute/internal/version"
)

// consoleFlags are the Console's own flags; serve --with-console takes them
// with a console- prefix.
type consoleFlags struct {
	listen, users, tlsCert, tlsKey, prom *string
}

func addConsoleFlags(fs *flag.FlagSet, prefix string) consoleFlags {
	return consoleFlags{
		listen:  fs.String(prefix+"listen", "127.0.0.1:9300", "Console listen address"),
		users:   fs.String(prefix+"users", "", "Console users file: users: [{name, role: viewer|operator|admin, token: env://VAR}]"),
		tlsCert: fs.String(prefix+"tls-cert", "", "serve the Console over HTTPS with this certificate"),
		tlsKey:  fs.String(prefix+"tls-key", "", "key for the Console certificate"),
		prom:    fs.String(prefix+"prometheus", "", "Prometheus HTTP API base URL for Dashboard time series (optional), e.g. http://prometheus:9090"),
	}
}

// startConsole serves the Console on its own listener; errors from the
// listener arrive on errs.
func startConsole(o consoleFlags, cli *clientv3.Client, prefix string, log *slog.Logger, errs chan<- error) (*http.Server, error) {
	data, err := os.ReadFile(*o.users)
	if err != nil {
		return nil, fmt.Errorf("users: %w", err)
	}
	users, err := console.LoadUsers(data)
	if err != nil {
		return nil, fmt.Errorf("users: %w", err)
	}
	if *o.tlsCert == "" {
		if host, _, err := net.SplitHostPort(*o.listen); err == nil {
			if ip := net.ParseIP(host); host == "" || (ip != nil && !ip.IsLoopback()) {
				log.Warn("console serves plain HTTP on a non-loopback address; tokens and new API keys travel unencrypted. Use a TLS certificate or a TLS proxy.")
			}
		}
	}
	srv := &console.Server{Store: kv.Etcd{Client: cli}, Prefix: prefix, Users: users, Log: log}
	if *o.prom != "" {
		srv.Prom = &console.Prometheus{URL: *o.prom}
	}
	hs := &http.Server{Addr: *o.listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if *o.tlsCert != "" {
			errs <- hs.ListenAndServeTLS(*o.tlsCert, *o.tlsKey)
		} else {
			errs <- hs.ListenAndServe()
		}
	}()
	log.Info("zevroute console started", "version", version.String(), "listen", *o.listen, "users", len(users), "prometheus", *o.prom != "")
	return hs, nil
}

func etcdClient(endpoints, ca, cert, key string) (*clientv3.Client, error) {
	cfg := clientv3.Config{Endpoints: strings.Split(endpoints, ","), DialTimeout: 5 * time.Second}
	if ca != "" {
		tlsCfg, err := etcdTLS(ca, cert, key)
		if err != nil {
			return nil, err
		}
		cfg.TLS = tlsCfg
	}
	cli, err := clientv3.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("etcd: %w", err)
	}
	return cli, nil
}

func consoleCmd(args []string) error {
	fs := flag.NewFlagSet("console", flag.ExitOnError)
	etcdEndpoints := fs.String("etcd", "", "comma-separated etcd endpoints (required)")
	etcdPrefix := fs.String("etcd-prefix", "/zevroute/v1", "etcd key prefix")
	etcdCA := fs.String("etcd-cacert", "", "etcd CA certificate")
	etcdCert := fs.String("etcd-cert", "", "etcd client certificate")
	etcdKey := fs.String("etcd-key", "", "etcd client key")
	o := addConsoleFlags(fs, "")
	_ = fs.Parse(args)

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if *etcdEndpoints == "" || *o.users == "" {
		return errors.New("--etcd and --users are required")
	}
	cli, err := etcdClient(*etcdEndpoints, *etcdCA, *etcdCert, *etcdKey)
	if err != nil {
		return err
	}
	defer cli.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	errs := make(chan error, 1)
	hs, err := startConsole(o, cli, *etcdPrefix, log, errs)
	if err != nil {
		return fmt.Errorf("--%w", err)
	}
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
