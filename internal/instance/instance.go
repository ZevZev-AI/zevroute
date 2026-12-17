// Package instance registers data-plane instances in the control store so
// operators can see which release each one runs (release convergence).
package instance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/kv"
)

// Prefix is where instances register under the release prefix.
const Prefix = "/runtime/instances/"

// Rejection is the last release an instance refused.
type Rejection struct {
	Release string    `json:"release"`
	Error   string    `json:"error"`
	At      time.Time `json:"at"`
}

// Info is one instance's heartbeat.
type Info struct {
	ID             string     `json:"id"`
	Version        string     `json:"version"`
	Role           string     `json:"role,omitempty"` // serve (default) or shadow-worker
	Admin          string     `json:"admin,omitempty"`
	Started        time.Time  `json:"started"`
	Updated        time.Time  `json:"updated"`
	SchemaVersions []int      `json:"schema_versions"`
	Release        string     `json:"release,omitempty"`
	Source         string     `json:"source,omitempty"` // etcd, lkg, bootstrap, file
	Rejected       *Rejection `json:"rejected,omitempty"`
	Switches       int        `json:"switches"`
	SwitchesStale  bool       `json:"switches_stale,omitempty"`
	SecretsLoaded  int        `json:"secrets_loaded,omitempty"`
	SecretsFailed  int        `json:"secrets_failed,omitempty"`
}

// NewID returns hostname-xxxx.
func NewID() string {
	h, _ := os.Hostname()
	if h == "" {
		h = "zevroute"
	}
	var r [2]byte
	_, _ = rand.Read(r[:])
	return h + "-" + hex.EncodeToString(r[:])
}

// Registrar keeps an instance's heartbeat key alive.
type Registrar struct {
	Store  kv.Store
	Prefix string
	Info   func() Info
	Every  time.Duration // default 5s
	TTL    time.Duration // default 15s
	Log    *slog.Logger
	// Kick, when signalled, publishes immediately (e.g. after a release load).
	Kick chan struct{}
}

// Run publishes heartbeats until ctx ends, then removes the key.
func (r *Registrar) Run(ctx context.Context) {
	every, ttl := r.Every, r.TTL
	if every <= 0 {
		every = 5 * time.Second
	}
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	key := ""
	beat := func() {
		info := r.Info()
		info.Updated = time.Now().UTC()
		key = r.Prefix + Prefix + info.ID
		data, _ := json.Marshal(info)
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := r.Store.PutTTL(cctx, key, data, ttl); err != nil && r.Log != nil && ctx.Err() == nil {
			r.Log.Warn("instance heartbeat failed", "error", err)
		}
	}
	beat()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			dctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = r.Store.Delete(dctx, key)
			cancel()
			return
		case <-t.C:
			beat()
		case <-r.Kick:
			beat()
		}
	}
}

// List returns every registered instance, sorted by id.
func List(ctx context.Context, store kv.Store, prefix string) ([]Info, error) {
	all, err := store.List(ctx, prefix+Prefix)
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(all))
	for _, data := range all {
		var i Info
		if json.Unmarshal(data, &i) == nil && i.ID != "" {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

// AdminURL turns an instance's advertised admin address into a URL.
func AdminURL(i Info) string {
	a := i.Admin
	if strings.HasPrefix(a, ":") {
		a = "127.0.0.1" + a
	}
	if !strings.Contains(a, "://") {
		a = "http://" + a
	}
	return a
}
