package zrctl

import (
	"context"
	"errors"
	"flag"
	"os"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/release"
)

func etcdClient(endpoints string) (*clientv3.Client, error) {
	if endpoints == "" {
		return nil, errors.New("--etcd is required")
	}
	return clientv3.New(clientv3.Config{Endpoints: strings.Split(endpoints, ","), DialTimeout: 5 * time.Second})
}

// ctl holds the flags and etcd connection shared by control-plane commands.
type ctl struct {
	fs       *flag.FlagSet
	etcd     *string
	prefix   *string
	client   *clientv3.Client
	kv       kv.Store
	cancel   context.CancelFunc
	ctx      context.Context
	username string
}

func newCtl(name string) *ctl {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	return &ctl{
		fs:     fs,
		etcd:   fs.String("etcd", os.Getenv("ZEVROUTE_ETCD"), "etcd endpoints (default $ZEVROUTE_ETCD)"),
		prefix: fs.String("prefix", "/zevroute/v1", "key prefix"),
	}
}

// parse parses flags (interspersed with positional arguments) and connects.
func (f *ctl) parse(args []string) ([]string, error) {
	pos, err := f.parseOffline(args)
	if err != nil {
		return nil, err
	}
	cli, err := etcdClient(*f.etcd)
	if err != nil {
		return nil, err
	}
	f.client, f.kv = cli, kv.Etcd{Client: cli}
	return pos, nil
}

// parseOffline parses flags without connecting to etcd.
func (f *ctl) parseOffline(args []string) ([]string, error) {
	var pos []string
	for {
		_ = f.fs.Parse(args)
		args = f.fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	f.ctx, f.cancel = context.WithTimeout(context.Background(), 30*time.Second)
	f.username = os.Getenv("USER")
	return pos, nil
}

func (f *ctl) close() {
	if f.cancel != nil {
		f.cancel()
	}
	if f.client != nil {
		_ = f.client.Close()
	}
}

func (f *ctl) manager() *release.Manager {
	return &release.Manager{Store: f.kv, Prefix: *f.prefix}
}
