package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Prometheus queries a Prometheus-compatible HTTP API. The Dashboard only
// sends its own fixed queries; label values from requests are escaped.
type Prometheus struct {
	URL  string
	HTTP *http.Client
}

// Sample is one labelled value.
type Sample struct {
	Labels map[string]string `json:"labels"`
	Value  float64           `json:"value"`
}

// Series is one labelled time series.
type Series struct {
	Labels map[string]string `json:"labels"`
	Points [][2]float64      `json:"points"` // [unix seconds, value]
}

type promResponse struct {
	Status    string `json:"status"`
	Error     string `json:"error"`
	ErrorType string `json:"errorType"`
	Data      struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
			Values [][2]any          `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

func (p *Prometheus) get(ctx context.Context, path string, q url.Values) (*promResponse, error) {
	c := p.HTTP
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.URL, "/")+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out promResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("prometheus: HTTP %d: %v", resp.StatusCode, err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("prometheus: %s: %s", out.ErrorType, out.Error)
	}
	return &out, nil
}

func promFloat(v any) float64 {
	s, _ := v.(string)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

// Query evaluates an instant query.
func (p *Prometheus) Query(ctx context.Context, q string, at time.Time) ([]Sample, error) {
	r, err := p.get(ctx, "/api/v1/query", url.Values{"query": {q}, "time": {strconv.FormatInt(at.Unix(), 10)}})
	if err != nil {
		return nil, err
	}
	if r.Data.ResultType != "vector" {
		return nil, errors.New("prometheus: expected a vector")
	}
	out := make([]Sample, 0, len(r.Data.Result))
	for _, x := range r.Data.Result {
		out = append(out, Sample{Labels: x.Metric, Value: promFloat(x.Value[1])})
	}
	sort.Slice(out, func(i, j int) bool { return labelKey(out[i].Labels) < labelKey(out[j].Labels) })
	return out, nil
}

// Range evaluates a range query.
func (p *Prometheus) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]Series, error) {
	r, err := p.get(ctx, "/api/v1/query_range", url.Values{"query": {q},
		"start": {strconv.FormatInt(start.Unix(), 10)}, "end": {strconv.FormatInt(end.Unix(), 10)},
		"step": {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)}})
	if err != nil {
		return nil, err
	}
	out := make([]Series, 0, len(r.Data.Result))
	for _, x := range r.Data.Result {
		s := Series{Labels: x.Metric}
		for _, v := range x.Values {
			ts, _ := v[0].(float64)
			s.Points = append(s.Points, [2]float64{ts, promFloat(v[1])})
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return labelKey(out[i].Labels) < labelKey(out[j].Labels) })
	return out, nil
}

func labelKey(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + m[k] + ",")
	}
	return b.String()
}

// esc quotes a label value for a PromQL matcher.
func esc(v string) string { return strconv.Quote(v) }

// Window describes the time range a Dashboard view covers.
type Window struct {
	Range time.Duration
	Step  time.Duration
	// Rate is the rate() window: wide enough for a few scrapes per step.
	Rate string
}

var windows = map[string]Window{
	"15m": {15 * time.Minute, 15 * time.Second, "1m"},
	"1h":  {time.Hour, 30 * time.Second, "2m"},
	"6h":  {6 * time.Hour, 3 * time.Minute, "5m"},
	"24h": {24 * time.Hour, 10 * time.Minute, "15m"},
	"7d":  {7 * 24 * time.Hour, time.Hour, "1h"},
}

func parseWindow(v string) (Window, string) {
	if w, ok := windows[v]; ok {
		return w, v
	}
	return windows["1h"], "1h"
}
