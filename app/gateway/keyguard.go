package gateway

import (
	"context"
	"log/slog"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/release"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// newKeyGuard disables failing keys with an audited disable_key switch,
// signed by this instance. The switch has no expiry: an operator restores
// the key by deleting it.
func newKeyGuard(cli *clientv3.Client, prefix, by string, switches *ops.Watcher, m *telemetry.Metrics, log *slog.Logger) *credential.Guard {
	mgr := &release.Manager{Store: kv.Etcd{Client: cli}, Prefix: prefix}
	return &credential.Guard{
		Switched: func(provider, key string) bool {
			return switches.Current().KeyDisabled(provider, key, time.Now()) != ""
		},
		Disable: func(ctx context.Context, provider, key, reason string) error {
			return mgr.SetSwitch(ctx, ops.Switch{
				ID: ops.KeySwitchID(provider, key), Type: ops.DisableKey, Provider: provider, Key: key,
				Reason: reason, By: by, CreatedAt: time.Now().UTC(),
			}, true)
		},
		OnDisable: func(provider, key string) { m.KeysDisabled.WithLabelValues(provider, key).Inc() },
		OnSpared:  func(provider, key string) { m.KeysSpared.WithLabelValues(provider, key).Inc() },
		Log:       log,
	}
}
