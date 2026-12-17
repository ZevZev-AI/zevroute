package outcome

import "testing"

func TestReplayMatrix(t *testing.T) {
	cases := []struct {
		c    Class
		r    Replay
		sem  Semantics
		want bool
	}{
		{ConnectFailed, ReplayPreSubmitOnly, CreatesJob, true},
		{Overloaded, ReplayPreSubmitOnly, Stateless, true},
		{Unavailable, ReplayDefiniteOnly, Stateless, true},
		{Unavailable, ReplayFull, CreatesJob, false},
		{Timeout, ReplayFull, Stateless, true},
		{Timeout, ReplayFull, BilledOnce, false},
		{Timeout, ReplayDefiniteOnly, Stateless, false},
		{Broken, ReplayFull, Stateless, true},
		{StreamBroken, ReplayFull, Stateless, false},
	}
	for _, c := range cases {
		if got := MayReplay(c.c, Effective(c.r, c.sem)); got != c.want {
			t.Errorf("%s under %s/%s = %v, want %v", c.c, c.r, c.sem, got, c.want)
		}
	}
}

func TestHealthPredicate(t *testing.T) {
	for _, c := range []Class{Cancelled, RequestInvalid, ContentFiltered, Skipped, OK} {
		if CountsFailure(c) {
			t.Errorf("%s must not count as a failure", c)
		}
	}
	for _, c := range []Class{ConnectFailed, Overloaded, Unavailable, Timeout, Broken, InvalidOutput, UpstreamAuth} {
		if !CountsFailure(c) {
			t.Errorf("%s must count as a failure", c)
		}
	}
}
