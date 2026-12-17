package console

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/breaker"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/instance"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// instanceState is what a gateway reports at /admin/state.
type instanceState struct {
	Draining bool                      `json:"draining"`
	Inflight int                       `json:"inflight"`
	Breakers map[string]breaker.Status `json:"breakers"`
	Keys     []credential.Cooling      `json:"keys"`
	Release  string                    `json:"release"`
}

// fleetError is an instance the Console could not reach.
type fleetError struct {
	Instance string `json:"instance"`
	Error    string `json:"error"`
}

// gateways lists live serving instances with an admin address.
func (s *Server) gateways(ctx context.Context) ([]instance.Info, error) {
	st, err := s.manager().Status(ctx)
	if err != nil {
		return nil, err
	}
	var out []instance.Info
	for _, i := range st.Instances {
		if i.Admin != "" && (i.Role == "" || i.Role == "serve") {
			out = append(out, i)
		}
	}
	return out, nil
}

func (s *Server) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 5 * time.Second}
}

// fanout calls path on every instance in parallel and decodes into a new
// T per instance. Unreachable instances are reported, not fatal.
func fanout[T any](ctx context.Context, s *Server, insts []instance.Info, path string) (map[string]T, []fleetError) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var mu sync.Mutex
	out := map[string]T{}
	var errs []fleetError
	var wg sync.WaitGroup
	for _, inst := range insts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var v T
			err := getJSON(ctx, s.client(), instance.AdminURL(inst)+path, &v)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, fleetError{Instance: inst.ID, Error: err.Error()})
				return
			}
			out[inst.ID] = v
		}()
	}
	wg.Wait()
	return out, errs
}

func getJSON(ctx context.Context, c *http.Client, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(v)
}

// fleetTrace is a trace with the instance that recorded it.
type fleetTrace struct {
	telemetry.Trace
	Instance string `json:"instance"`
}

// fleetTraces queries traces on every instance and merges them, newest
// first.
func (s *Server) fleetTraces(ctx context.Context, q url.Values, limit int) ([]fleetTrace, []fleetError, error) {
	insts, err := s.gateways(ctx)
	if err != nil {
		return nil, nil, err
	}
	q.Set("limit", fmt.Sprint(limit))
	got, errs := fanout[struct {
		Traces []telemetry.Trace `json:"traces"`
	}](ctx, s, insts, "/admin/traces?"+q.Encode())
	var all []fleetTrace
	for id, r := range got {
		for _, t := range r.Traces {
			all = append(all, fleetTrace{Trace: t, Instance: id})
		}
	}
	sortTraces(all)
	if len(all) > limit {
		all = all[:limit]
	}
	return all, errs, nil
}
