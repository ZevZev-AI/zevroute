package dialect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

func TestTokenCacheRefreshAndFailures(t *testing.T) {
	var calls atomic.Int32
	var status atomic.Int32
	status.Store(200)
	expires := atomic.Int32{}
	expires.Store(100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if s := status.Load(); s != 200 {
			w.WriteHeader(int(s))
			fmt.Fprint(w, `{"error":"invalid_client"}`)
			return
		}
		fmt.Fprintf(w, `{"access_token":"t%d","expires_in":%d}`, n, expires.Load())
	}))
	defer srv.Close()
	c := NewClient()
	auth := config.DialectAuth{Type: config.AuthClientCredentials, TokenURL: srv.URL}
	tr, err := newTokenRequest(auth, nil, "id:secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	get := func() string {
		t.Helper()
		tok, err := c.token(ctx, tr)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	if a, b := get(), get(); a != "t1" || b != "t1" || calls.Load() != 1 {
		t.Fatalf("cached tokens = %s %s after %d calls", a, b, calls.Load())
	}

	// Past the refresh point a new token is fetched.
	e := c.tokens.entry(tr, time.Now())
	e.refreshAt = time.Now().Add(-time.Second)
	if got := get(); got != "t2" {
		t.Fatalf("refreshed token = %s", got)
	}

	// The endpoint fails while the token is still valid: keep using it.
	e.refreshAt = time.Now().Add(-time.Second)
	status.Store(503)
	if got := get(); got != "t2" {
		t.Fatalf("token during outage = %s", got)
	}

	// A short-lived token is refreshed on every call (margin >= its life).
	status.Store(200)
	expires.Store(1)
	e.errUntil = time.Time{}
	tr2, _ := newTokenRequest(auth, nil, "id2:secret")
	t1, _ := c.token(ctx, tr2)
	t2, _ := c.token(ctx, tr2)
	if t1 == t2 {
		t.Fatalf("short-lived token reused: %s", t1)
	}

	// A rejected credential is remembered: no second call to the endpoint.
	status.Store(401)
	tr3, _ := newTokenRequest(auth, nil, "id3:secret")
	before := calls.Load()
	for range 3 {
		_, err := c.token(ctx, tr3)
		var te *TokenError
		if !errors.As(err, &te) || te.Class != outcome.UpstreamAuth {
			t.Fatalf("err = %v", err)
		}
	}
	if calls.Load()-before != 1 {
		t.Fatalf("rejected credential fetched %d times", calls.Load()-before)
	}
}

func TestClientSecretForms(t *testing.T) {
	for in, want := range map[string]string{
		`{"client_id":"a","client_secret":"b:c"}`: "a|b:c",
		"a:b:c": "a|b:c",
	} {
		id, s, err := clientSecret(in)
		if err != nil || id+"|"+s != want {
			t.Errorf("%s -> %s|%s %v", in, id, s, err)
		}
	}
	for _, bad := range []string{"nocolon", ":x", `{"client_id":"a"}`} {
		if _, _, err := clientSecret(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
