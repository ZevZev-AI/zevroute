package planner

import (
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/ops"
)

func sw(id string, typ ops.Type, mut func(*ops.Switch)) ops.Switch {
	s := ops.Switch{ID: id, Type: typ, Reason: "test", CreatedAt: time.Now()}
	if mut != nil {
		mut(&s)
	}
	return s
}

func envWith(snap *config.Snapshot, stale bool, list ...ops.Switch) Env {
	return Env{Switches: ops.NewView(list, stale), Targets: snap.Targets}
}

func names(st Stage) []string {
	var out []string
	for _, a := range st.Order {
		out = append(out, a.Target.Name)
	}
	return out
}

func skipReason(st Stage, target string) string {
	for _, s := range st.Skipped {
		if s.Target == target {
			return s.Reason
		}
	}
	return ""
}

func TestSwitchDisableScopes(t *testing.T) {
	snap := load(t)
	now := time.Now()
	scene := snap.Scenes["weighted"]

	p := BuildEnv(scene, features(1), envWith(snap, false, sw("s1", ops.DisableTarget, func(s *ops.Switch) { s.Target = "relay" })), now)
	if got := names(p.Stages[0]); len(got) != 1 || got[0] != "quota" || skipReason(p.Stages[0], "relay") != "switch_disabled" {
		t.Fatalf("disable_target: order=%v skipped=%v", got, p.Stages[0].Skipped)
	}
	if len(p.Switches) != 1 || p.Switches[0] != "s1" {
		t.Fatalf("plan switches = %v", p.Switches)
	}

	// Scoped to another scene: no effect here.
	p = BuildEnv(scene, features(1), envWith(snap, false, sw("s1", ops.DisableTarget, func(s *ops.Switch) { s.Target = "relay"; s.Scene = "lanes" })), now)
	if len(p.Stages[0].Order) != 2 || len(p.Switches) != 0 {
		t.Fatalf("scene-scoped switch leaked: %v", names(p.Stages[0]))
	}

	// disable_model matches the target's upstream model by glob.
	p = BuildEnv(scene, features(1), envWith(snap, false, sw("s2", ops.DisableModel, func(s *ops.Switch) { s.Model = "m[12]" })), now)
	if len(p.Stages[0].Order) != 0 || p.Stages[0].SkipNote != "no_eligible" || names(p.Stages[1])[0] != "official" {
		t.Fatalf("disable_model: %v / %v", p.Stages[0].Skipped, names(p.Stages[1]))
	}

	// disable_provider takes out everything on the provider.
	p = BuildEnv(scene, features(1), envWith(snap, false, sw("s3", ops.DisableProvider, func(s *ops.Switch) { s.Provider = "p" })), now)
	if len(p.Stages[0].Order)+len(p.Stages[1].Order) != 0 {
		t.Fatal("disable_provider left candidates")
	}

	// Expired switches do nothing.
	past := now.Add(-time.Minute)
	p = BuildEnv(scene, features(1), envWith(snap, false, sw("s4", ops.DisableTarget, func(s *ops.Switch) { s.Target = "relay"; s.ExpiresAt = &past })), now)
	if len(p.Stages[0].Order) != 2 {
		t.Fatal("expired switch applied")
	}
}

func TestSwitchPauseForceScale(t *testing.T) {
	snap := load(t)
	now := time.Now()
	scene := snap.Scenes["weighted"]

	p := BuildEnv(scene, features(1), envWith(snap, false, sw("p1", ops.PauseStage, func(s *ops.Switch) { s.Scene = "weighted"; s.Stage = "discount" })), now)
	if !p.Stages[0].SkipAll || p.Stages[0].SkipNote != "switch_paused" || names(p.Stages[1])[0] != "official" {
		t.Fatalf("pause: %+v", p.Stages[0])
	}

	// force_target prepends a stage; the chain stays as fallback.
	p = BuildEnv(scene, features(1), envWith(snap, false, sw("f1", ops.ForceTarget, func(s *ops.Switch) { s.Scene = "weighted"; s.Target = "official" })), now)
	if len(p.Stages) != 3 || p.Stages[0].Stage.Spec.Name != "switch:force" || names(p.Stages[0])[0] != "official" {
		t.Fatalf("force: %d stages, first %v", len(p.Stages), names(p.Stages[0]))
	}
	if scene.Chain[0].Spec.Name != "discount" || len(scene.Chain[0].Candidates) != 2 {
		t.Fatal("force mutated the compiled scene")
	}
	// exclusive: only the forced target.
	p = BuildEnv(scene, features(1), envWith(snap, false, sw("f2", ops.ForceTarget, func(s *ops.Switch) { s.Scene = "weighted"; s.Target = "canary"; s.Exclusive = true })), now)
	if len(p.Stages) != 1 || names(p.Stages[0])[0] != "canary" {
		t.Fatalf("exclusive force: %d stages", len(p.Stages))
	}
	// A forced target still has to be allowed: disable wins.
	p = BuildEnv(scene, features(1), envWith(snap, false,
		sw("f3", ops.ForceTarget, func(s *ops.Switch) { s.Scene = "weighted"; s.Target = "official"; s.Exclusive = true }),
		sw("d3", ops.DisableTarget, func(s *ops.Switch) { s.Target = "official" })), now)
	if len(p.Stages[0].Order) != 0 || skipReason(p.Stages[0], "official") != "switch_disabled" {
		t.Fatal("disabled forced target was planned")
	}

	// scale_weight: relay 70 * 0.1 = 7 vs quota 30.
	const n = 20000
	e := envWith(snap, false, sw("w1", ops.ScaleWeight, func(s *ops.Switch) { s.Target = "relay"; s.Factor = 0.1 }))
	counts := map[string]int{}
	for i := 0; i < n; i++ {
		counts[BuildEnv(scene, features(i), e, now).Stages[0].Order[0].Target.Name]++
	}
	if !near(counts["relay"], n*7/37, n) {
		t.Fatalf("scaled split = %v", counts)
	}
}

func TestStaleDropsFailOpenSwitches(t *testing.T) {
	snap := load(t)
	now := time.Now()
	scene := snap.Scenes["weighted"]
	list := []ops.Switch{
		sw("d", ops.DisableTarget, func(s *ops.Switch) { s.Target = "relay" }),                                          // fail_closed by default
		sw("f", ops.ForceTarget, func(s *ops.Switch) { s.Scene = "weighted"; s.Target = "canary"; s.Exclusive = true }), // fail_open by default
		sw("q", ops.DisableTarget, func(s *ops.Switch) { s.Target = "quota"; s.FailMode = ops.FailOpen }),
	}
	p := BuildEnv(scene, features(1), envWith(snap, true, list...), now)
	if len(p.Stages) != 2 {
		t.Fatalf("stale fail_open force still applied: %d stages", len(p.Stages))
	}
	if skipReason(p.Stages[0], "relay") != "switch_disabled" || skipReason(p.Stages[0], "quota") != "" {
		t.Fatalf("stale: skipped=%v", p.Stages[0].Skipped)
	}
}
