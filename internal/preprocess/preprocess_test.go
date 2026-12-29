package preprocess

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/spool"
)

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false,
		"fe80::1": false, "fd00::1": false, "::ffff:127.0.0.1": false, "224.0.0.1": false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestCheckURL(t *testing.T) {
	f := newFetcher([]string{"*.example.com", "cdn.test"}, false)
	for raw, ok := range map[string]bool{
		"https://img.example.com/a.png": true,
		"http://CDN.test/a.png":         true,
		"https://example.com/a.png":     false, // glob needs a subdomain
		"https://evil.test/a.png":       false,
		"file:///etc/passwd":            false,
		"gopher://img.example.com/":     false,
		"https://u:p@img.example.com/a": false,
	} {
		u, _ := url.Parse(raw)
		if err := f.checkURL(u); (err == nil) != ok {
			t.Errorf("checkURL(%s) = %v, want ok=%v", raw, err, ok)
		}
	}
}

func TestDataURL(t *testing.T) {
	data, mt, err := decodeDataURL("data:image/png;base64,aGVsbG8=", 100)
	if err != nil || string(data) != "hello" || mt != "image/png" {
		t.Fatalf("%q %q %v", data, mt, err)
	}
	if _, _, err := decodeDataURL("data:image/png;base64,aGVsbG8=", 3); !errors.Is(err, errTooLarge) {
		t.Fatalf("limit: %v", err)
	}
	if _, _, err := decodeDataURL("data:image/png;base64,***", 100); err == nil {
		t.Fatal("bad base64 accepted")
	}
}

func TestRedirects(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/r1":
			http.Redirect(w, r, "/r2", http.StatusFound)
		case "/r2":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/escape":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "image/gif")
			w.Write([]byte("GIF89a"))
		}
	}))
	defer srv.Close()
	f := newFetcher(nil, true)
	ctx := context.Background()
	if data, mt, err := f.load(ctx, srv.URL+"/r1", 100); err != nil || mt != "image/gif" || string(data) != "GIF89a" {
		t.Fatalf("redirect chain: %q %q %v", data, mt, err)
	}
	if _, _, err := f.load(ctx, srv.URL+"/loop", 100); err == nil {
		t.Fatal("redirect loop followed")
	}
	if _, _, err := f.load(ctx, srv.URL+"/escape", 100); err == nil {
		t.Fatal("redirect to file: followed")
	}
	// Without allow_private even the first hop is refused at connect time.
	if _, _, err := newFetcher(nil, false).load(ctx, srv.URL+"/ok", 100); err == nil || !strings.Contains(err.Error(), "not public") {
		t.Fatalf("private address: %v", err)
	}
}

func TestAdmissionFullOverflow(t *testing.T) {
	var calls int
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewEncoder(w).Encode(map[string]any{"assets": []map[string]string{{"url": "https://prepared/1"}}})
	}))
	defer remote.Close()
	spec := config.Preprocessor{Kind: "media",
		Backends: []config.PreBackend{{Name: "local", MaxConcurrency: 1}, {Name: "svc", Kind: "remote", URL: remote.URL}},
		Overflow: []config.PreOverflow{{From: "local", When: []string{"admission_full"}, To: "svc"}},
		Limits:   config.MediaLimits{AllowPrivate: true}}
	cp := &config.CPreprocessor{Name: "m", Spec: spec, Fingerprint: "x", MaxAsset: 1 << 20, MaxBatch: 1 << 20, SignedTTL: time.Hour, Weights: []int{1, 0}}
	reg := &Registry{}
	pl := reg.pipeline(cp)
	assets := []asset{{url: "data:image/png;base64,aGVsbG8="}}
	ctx := context.Background()

	urls, used, err := pl.runOn(ctx, pl.byName["local"], assets, config.OutputInline, true, nil)
	if err != nil || used != "local" || urls[0] != assets[0].url || calls != 0 {
		t.Fatalf("idle local: %v %s %v calls=%d", urls, used, err, calls)
	}
	pl.byName["local"].slots <- struct{}{} // local is full
	urls, used, err = pl.runOn(ctx, pl.byName["local"], assets, config.OutputInline, true, nil)
	if err != nil || used != "svc" || urls[0] != "https://prepared/1" || calls != 1 {
		t.Fatalf("overflow: %v %s %v calls=%d", urls, used, err, calls)
	}
	// Only one overflow: a full target backend waits for its deadline
	// instead of bouncing further.
	if reg.pipeline(cp) != pl {
		t.Fatal("runtime rebuilt for an unchanged spec")
	}
	cp2 := *cp
	cp2.Fingerprint = "y"
	if reg.pipeline(&cp2) == pl || len(reg.pipes) != 1 {
		t.Fatal("old runtime kept after a spec change")
	}
}

func TestLargeMediaIsSpooled(t *testing.T) {
	big := make([]byte, 300<<10)
	copy(big, "GIF89a")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/small" {
			w.Write([]byte("GIF89a-small"))
			return
		}
		w.Write(big)
	}))
	defer srv.Close()
	sp, err := spool.New(t.TempDir(), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	spec := config.Preprocessor{Kind: "media", Backends: []config.PreBackend{{Name: "local"}}, Limits: config.MediaLimits{AllowPrivate: true}}
	cp := &config.CPreprocessor{Name: "m", Spec: spec, Fingerprint: "x", MaxAsset: 1 << 20, MaxBatch: 4 << 20, StreamOver: 64 << 10, Weights: []int{1}}
	reg := &Registry{Spool: sp}
	pl := reg.pipeline(cp)
	var kept []*spool.Blob
	keep := func(b *spool.Blob) { kept = append(kept, b) }
	urls, _, err := pl.runOn(context.Background(), pl.byName["local"], []asset{{url: srv.URL + "/big"}, {url: srv.URL + "/small"}}, config.OutputInline, true, keep)
	if err != nil {
		t.Fatal(err)
	}
	// The large asset is a spool marker, never a base64 string in memory;
	// the small one stays inline.
	if len(kept) != 1 || urls[0] != kept[0].DataURL() || !strings.HasPrefix(urls[0], "data:image/gif;base64,ZRSPOOL") || len(urls[0]) > 100 {
		t.Fatalf("big asset url %q (kept %d)", urls[0], len(kept))
	}
	if urls[1] != "data:image/gif;base64,"+base64.StdEncoding.EncodeToString([]byte("GIF89a-small")) {
		t.Fatalf("small asset url %q", urls[1])
	}
	if sp.Used() != int64(len(big)) {
		t.Fatalf("spool holds %d bytes", sp.Used())
	}
	c := &Cache{}
	c.keep(sp, kept[0])
	c.Close()
	if sp.Used() != 0 {
		t.Fatal("cache close kept the blob")
	}
}
