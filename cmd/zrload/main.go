// Command zrload sends steady demo traffic through a ZevRoute gateway, so the
// Dashboard has something to show in the docker compose demo.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type scene struct {
	name   string
	weight int
}

func parseScenes(s string) ([]scene, int, error) {
	var out []scene
	total := 0
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, w, ok := strings.Cut(part, "=")
		weight := 1
		if ok {
			n, err := strconv.Atoi(w)
			if err != nil || n < 0 {
				return nil, 0, fmt.Errorf("bad weight in %q", part)
			}
			weight = n
		}
		out = append(out, scene{name, weight})
		total += weight
	}
	if total == 0 {
		return nil, 0, fmt.Errorf("no scenes")
	}
	return out, total, nil
}

func main() {
	url := flag.String("url", "http://localhost:8080/v1/chat/completions", "gateway chat completions URL")
	token := flag.String("token", os.Getenv("ZR_LOAD_TOKEN"), "caller token (default $ZR_LOAD_TOKEN)")
	scenesFlag := flag.String("scenes", "comment-moderation=8,post-analysis=2", "scene=weight list")
	qps := flag.Float64("qps", 5, "requests per second")
	concurrency := flag.Int("concurrency", 32, "maximum requests in flight")
	duration := flag.Duration("duration", 0, "stop after this long (0: run until interrupted)")
	report := flag.Duration("report", 30*time.Second, "log a summary this often")
	flag.Parse()
	scenes, total, err := parseScenes(*scenesFlag)
	if err != nil {
		log.Fatal(err)
	}
	if *qps <= 0 || *concurrency <= 0 {
		log.Fatal("qps and concurrency must be positive")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}

	client := &http.Client{Timeout: 90 * time.Second}
	sem := make(chan struct{}, *concurrency)
	var wg sync.WaitGroup
	var sent, dropped atomic.Int64
	var mu sync.Mutex
	codes := map[string]int{}

	pick := func() string {
		n := rand.IntN(total)
		for _, s := range scenes {
			if n < s.weight {
				return s.name
			}
			n -= s.weight
		}
		return scenes[0].name
	}
	fire := func(name string) {
		defer wg.Done()
		defer func() { <-sem }()
		body := fmt.Sprintf(`{"messages":[{"role":"user","content":"demo request %d"}],"response_format":{"type":"json_object"}}`, rand.IntN(1e6))
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, *url, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+*token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-ZR-Scene", name)
		key := "error"
		if res, err := client.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			key = strconv.Itoa(res.StatusCode)
			if fb := res.Header.Get("X-ZR-Fallback"); fb != "" {
				key += " fallback=" + fb
			}
		} else if ctx.Err() != nil {
			return
		}
		mu.Lock()
		codes[name+" "+key]++
		mu.Unlock()
	}

	tick := time.NewTicker(time.Duration(float64(time.Second) / *qps))
	defer tick.Stop()
	rep := time.NewTicker(*report)
	defer rep.Stop()
	log.Printf("zrload: %.1f req/s to %s (%s)", *qps, *url, *scenesFlag)
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			log.Printf("zrload: stopped after %d requests (%d dropped at the concurrency limit)", sent.Load(), dropped.Load())
			return
		case <-rep.C:
			mu.Lock()
			log.Printf("zrload: sent %d, dropped %d, results %v", sent.Load(), dropped.Load(), codes)
			codes = map[string]int{}
			mu.Unlock()
		case <-tick.C:
			select {
			case sem <- struct{}{}:
				sent.Add(1)
				wg.Add(1)
				go fire(pick())
			default:
				dropped.Add(1)
			}
		}
	}
}
