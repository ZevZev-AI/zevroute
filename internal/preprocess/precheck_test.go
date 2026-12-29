package preprocess

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/request"
)

func TestProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/206":
			w.Header().Set("Content-Range", "bytes 0-0/4096")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("x"))
		case "/416":
			w.Header().Set("Content-Range", "bytes */77")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		case "/star":
			w.Header().Set("Content-Range", "bytes 0-0/*")
			w.WriteHeader(http.StatusPartialContent)
		case "/200":
			w.Header().Set("Content-Length", "12")
			w.Write([]byte("hello world!"))
		case "/chunked":
			w.Write([]byte("abc"))
			w.(http.Flusher).Flush()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	f := newFetcher(nil, true)
	for path, want := range map[string]int64{"/206": 4096, "/416": 77, "/200": 12, "/star": -1, "/chunked": -1, "/404": -1} {
		n, ok := f.probe(context.Background(), srv.URL+path)
		if (want < 0 && ok) || (want >= 0 && (!ok || n != want)) {
			t.Errorf("%s: probe = %d, %v; want %d", path, n, ok, want)
		}
	}
	// The probe obeys the same address rules as downloads.
	if _, ok := newFetcher(nil, false).probe(context.Background(), srv.URL+"/206"); ok {
		t.Error("probe reached a private address")
	}
}

func TestDataSize(t *testing.T) {
	for ref, want := range map[string]int64{
		"data:image/png;base64,QUJD": 3, "data:image/png;base64,QUI=": 2, "data:image/png;base64,QQ==": 1, "data:,": 0,
	} {
		if got := dataSize(ref); got != want {
			t.Errorf("dataSize(%s) = %d, want %d", ref, got, want)
		}
	}
}

func TestOriginalRefsAllowed(t *testing.T) {
	hosts := map[string]bool{"cdn.example.com": true}
	for url, ok := range map[string]bool{
		"https://cdn.example.com/a.png":  true,
		"https://CDN.example.com:8443/a": true,
		"http://cdn.example.com/a.png":   false, // https only
		"https://evil.example.com/a.png": false,
		"data:image/png;base64,QUJD":     true,
	} {
		req, err := request.Parse([]byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + url + `"}}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := OriginalRefsAllowed(req, hosts); got != ok {
			t.Errorf("%s: allowed = %v, want %v", url, got, ok)
		}
		if !OriginalRefsAllowed(req, nil) {
			t.Errorf("%s: nil hosts must allow", url)
		}
	}
}
