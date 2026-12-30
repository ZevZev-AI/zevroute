package planner

import (
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// BenchmarkBuild measures planning alone (rules, variants, weighted picks,
// adaptive shares, spillover) for one request. See docs/benchmark.md.
func BenchmarkBuild(b *testing.B) {
	snap, err := config.Load([]byte(doc), "r", 1, "test")
	if err != nil {
		b.Fatal(err)
	}
	reqs := make([]request.Features, 1024)
	for i := range reqs {
		reqs[i] = features(i)
	}
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	for _, scene := range []string{"weighted", "ab"} {
		b.Run(scene, func(b *testing.B) {
			sc := snap.Scenes[scene]
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				_ = Build(sc, reqs[i%len(reqs)], health{}, now)
			}
		})
	}
}
