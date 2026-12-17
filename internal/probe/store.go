package probe

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/kv"
)

// Prefix is where the latest report per target is kept.
const Prefix = "/probes/"

// Save stores r as the latest report for its target.
func Save(ctx context.Context, store kv.Store, prefix string, r Report) error {
	data, _ := json.Marshal(r)
	return store.Put(ctx, prefix+Prefix+r.Provider+"/"+r.Target, data)
}

// Latest returns the stored reports of provider by target.
func Latest(ctx context.Context, store kv.Store, prefix, provider string) (map[string]Report, error) {
	all, err := store.List(ctx, prefix+Prefix+provider+"/")
	if err != nil {
		return nil, err
	}
	out := map[string]Report{}
	for k, data := range all {
		var r Report
		if json.Unmarshal(data, &r) == nil {
			out[strings.TrimPrefix(k, prefix+Prefix+provider+"/")] = r
		}
	}
	return out, nil
}
