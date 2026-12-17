package executor

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/budget"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/planner"
)

// detailHedgeLost marks the attempt of a hedge that the other one beat.
const detailHedgeLost = "hedge_lost"

var errHedgeLost = errors.New("hedge lost")

// hedgeRun is one attempt of a hedged pair.
type hedgeRun struct {
	a    planner.Attempt
	res  dialect.Result
	key  credential.Key
	sent bool
}

// hedge runs design §4.5 for the first candidate of a pick: hedged stage:
// first is sent at once; if it has not started answering the caller after
// hedge_after_ms (and the stage is under its hedge ratio), second is sent
// too. Whichever writes first wins the response and cancels the other.
// It returns the attempts that ran, the winner first.
func (r *run) hedge(ctx context.Context, st *config.CStage, first, second planner.Attempt, limit time.Time) []*hedgeRun {
	gate := &hedgeGate{w: r.w}
	launch := func(a planner.Attempt, isHedge bool) (*hedgeRun, *hedgeWriter, chan struct{}) {
		h := &hedgeRun{a: a}
		hctx, cancel := context.WithCancel(ctx)
		hw := gate.writer(cancel)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer cancel()
			h.res, h.key, h.sent = r.attempt(hctx, st, a, r.e.Now(), limit, map[string]bool{}, hw, isHedge)
		}()
		return h, hw, done
	}
	share := r.e.hedgeShare(r.scene, st.Spec.Name)
	share.seen()
	count := func(result string) {
		if r.e.Metrics != nil {
			r.e.Metrics.Hedges.WithLabelValues(r.scene, st.Spec.Name, result).Inc()
		}
	}

	// The trace lists the pair by start time, not by who finished first.
	r.mu.Lock()
	mark := len(r.out.Attempts)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		tail := r.out.Attempts[mark:]
		sort.SliceStable(tail, func(i, j int) bool { return tail[i].StartMS < tail[j].StartMS })
		r.mu.Unlock()
	}()

	h1, w1, d1 := launch(first, false)
	timer := time.NewTimer(st.HedgeAfter)
	defer timer.Stop()
	select {
	case <-d1:
		count("not_needed")
		return []*hedgeRun{h1}
	case <-timer.C:
	}
	if w1.started() || !budget.CanStart(r.e.Now(), limit, st.MinStart) {
		<-d1
		count("not_needed")
		return []*hedgeRun{h1}
	}
	if !share.take(st.HedgeMaxRatio) {
		<-d1
		count("limited")
		return []*hedgeRun{h1}
	}
	h2, _, d2 := launch(second, true)
	<-d1
	<-d2
	switch {
	case h2.res.Class == outcome.OK || h2.res.Committed:
		count("hedge_won")
		r.layer(4)
		return []*hedgeRun{h2, h1}
	case h1.res.Class == outcome.OK || h1.res.Committed:
		count("primary_won")
	default:
		count("both_failed")
	}
	return []*hedgeRun{h1, h2}
}

// hedgePartner is the next candidate a hedge may race against.
func hedgePartner(rest []planner.Attempt, tried, badDomains map[string]bool) (planner.Attempt, bool) {
	for _, a := range rest {
		if !tried[a.Target.Name] && !badDomains[a.Target.Provider.FaultDomain] {
			return a, true
		}
	}
	return planner.Attempt{}, false
}

// hedgeShare keeps a stage's hedge ratio on this instance.
type hedgeShare struct {
	mu       sync.Mutex
	requests float64
	hedges   float64
}

// seen counts one request entering the stage. Counts decay so the ratio
// follows recent traffic.
func (s *hedgeShare) seen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	if s.requests > 2000 {
		s.requests /= 2
		s.hedges /= 2
	}
}

// take reports whether one more hedge stays within ratio of the requests
// seen (allowing a single hedge of headroom), and counts it.
func (s *hedgeShare) take(ratio float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hedges+1 > ratio*s.requests+1 {
		return false
	}
	s.hedges++
	return true
}

func (e *Executor) hedgeShare(scene, stage string) *hedgeShare {
	e.hedgeMu.Lock()
	defer e.hedgeMu.Unlock()
	if e.hedges == nil {
		e.hedges = map[string]*hedgeShare{}
	}
	k := scene + "\x00" + stage
	s := e.hedges[k]
	if s == nil {
		s = &hedgeShare{}
		e.hedges[k] = s
	}
	return s
}

// hedgeGate lets exactly one of the hedged attempts write the response.
type hedgeGate struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	writers []*hedgeWriter
	winner  *hedgeWriter
}

func (g *hedgeGate) writer(cancel context.CancelFunc) *hedgeWriter {
	g.mu.Lock()
	defer g.mu.Unlock()
	hw := &hedgeWriter{g: g, h: http.Header{}, cancel: cancel}
	g.writers = append(g.writers, hw)
	return hw
}

// hedgeWriter buffers an attempt's headers until it claims the response.
type hedgeWriter struct {
	g      *hedgeGate
	h      http.Header
	cancel context.CancelFunc
	state  int // 0 open, 1 won, 2 lost
}

func (hw *hedgeWriter) Header() http.Header { return hw.h }

// claim makes hw the writer of the response unless another attempt
// already is; the losers are cancelled.
func (hw *hedgeWriter) claim() bool {
	g := hw.g
	g.mu.Lock()
	defer g.mu.Unlock()
	if hw.state == 0 {
		if g.winner == nil {
			g.winner, hw.state = hw, 1
			for k, v := range hw.h {
				g.w.Header()[k] = v
			}
			for _, o := range g.writers {
				if o != hw {
					o.state = 2
					o.cancel()
				}
			}
		} else {
			hw.state = 2
		}
	}
	return hw.state == 1
}

func (hw *hedgeWriter) WriteHeader(code int) {
	if hw.claim() {
		hw.g.w.WriteHeader(code)
	}
}

func (hw *hedgeWriter) Write(b []byte) (int, error) {
	if !hw.claim() {
		return 0, errHedgeLost
	}
	return hw.g.w.Write(b)
}

// FlushError lets http.ResponseController flush the winner's stream.
func (hw *hedgeWriter) FlushError() error {
	if !hw.claim() {
		return errHedgeLost
	}
	return http.NewResponseController(hw.g.w).Flush()
}

func (hw *hedgeWriter) started() bool {
	hw.g.mu.Lock()
	defer hw.g.mu.Unlock()
	return hw.state != 0
}

func (hw *hedgeWriter) lost() bool {
	hw.g.mu.Lock()
	defer hw.g.mu.Unlock()
	return hw.state == 2
}
