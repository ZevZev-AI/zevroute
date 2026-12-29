package dialect

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// tokenRequest is authentication the client completes when it sends: an
// OAuth exchange (the credential, a service account key file or a client id
// and secret, is traded for a short-lived access token placed in header),
// or a SigV4 signature over the final request.
type tokenRequest struct {
	auth     config.DialectAuth
	tokenURL string // templated; empty for service_account means token_uri
	audience string
	key      string
	header   string
	prefix   string
	// service and region scope sigv4 signatures (templated).
	service, region string
}

func newTokenRequest(auth config.DialectAuth, vars map[string]string, key string) (*tokenRequest, error) {
	tr := &tokenRequest{auth: auth, key: key, header: auth.Name, prefix: auth.Prefix}
	if tr.header == "" {
		tr.header, tr.prefix = "Authorization", "Bearer "
	}
	var err error
	if auth.TokenURL != "" {
		if tr.tokenURL, err = mapping.Template(auth.TokenURL, vars); err != nil {
			return nil, fmt.Errorf("auth token_url: %w", err)
		}
	}
	if auth.Audience != "" {
		if tr.audience, err = mapping.Template(auth.Audience, vars); err != nil {
			return nil, fmt.Errorf("auth audience: %w", err)
		}
	}
	if auth.Type == config.AuthSigV4 {
		if tr.service, err = mapping.Template(auth.Service, vars); err != nil {
			return nil, fmt.Errorf("auth service: %w", err)
		}
		if tr.region, err = mapping.Template(auth.Region, vars); err != nil {
			return nil, fmt.Errorf("auth region: %w", err)
		}
	}
	return tr, nil
}

// TokenError is a failed token exchange; Class says how the attempt is
// counted (upstream_auth for a rejected credential, overloaded or
// connect_failed when the token endpoint is unhealthy).
type TokenError struct {
	Class  outcome.Class
	Detail string
}

func (e *TokenError) Error() string { return "token: " + e.Detail }

// tokenCache holds access tokens by exchange (credential, endpoint, scope),
// fetching each at most once at a time and refreshing before expiry.
type tokenCache struct {
	mu sync.Mutex
	m  map[string]*tokenEntry
}

type tokenEntry struct {
	mu        sync.Mutex // held while fetching
	token     string
	refreshAt time.Time
	expires   time.Time
	err       error
	errUntil  time.Time
}

// Failed exchanges are remembered briefly so a bad credential does not
// hammer the token endpoint once per request.
const (
	tokenAuthErrorTTL  = 30 * time.Second
	tokenOtherErrorTTL = 5 * time.Second
	tokenFetchTimeout  = 10 * time.Second
	maxTokenBody       = 64 << 10
)

func (c *tokenCache) entry(tr *tokenRequest, now time.Time) *tokenEntry {
	h := sha256.New()
	for _, s := range []string{tr.auth.Type, tr.tokenURL, tr.auth.Scope, tr.audience, tr.auth.ClientAuth, tr.key} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	k := hex.EncodeToString(h.Sum(nil))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*tokenEntry{}
	}
	e, ok := c.m[k]
	if !ok {
		if len(c.m) >= 1024 {
			for key, old := range c.m {
				if old.mu.TryLock() {
					if now.After(old.expires) && now.After(old.errUntil) {
						delete(c.m, key)
					}
					old.mu.Unlock()
				}
			}
		}
		e = &tokenEntry{}
		c.m[k] = e
	}
	return e
}

// token returns a valid access token for tr.
func (c *Client) token(ctx context.Context, tr *tokenRequest) (string, error) {
	now := time.Now()
	e := c.tokens.entry(tr, now)
	e.mu.Lock()
	defer e.mu.Unlock()
	now = time.Now()
	if e.token != "" && now.Before(e.refreshAt) {
		return e.token, nil
	}
	if e.err != nil && now.Before(e.errUntil) {
		return "", e.err
	}
	tok, ttl, err := c.fetchToken(ctx, tr)
	now = time.Now()
	if err != nil {
		if ctx.Err() != nil {
			// The caller gave up; let the next request try afresh.
			return "", err
		}
		e.err = err
		e.errUntil = now.Add(tokenOtherErrorTTL)
		var te *TokenError
		if errors.As(err, &te) && te.Class == outcome.UpstreamAuth {
			e.errUntil = now.Add(tokenAuthErrorTTL)
		}
		// A token that has not expired yet still serves while the
		// endpoint is unhealthy.
		if e.token != "" && now.Before(e.expires) {
			return e.token, nil
		}
		return "", err
	}
	margin := min(max(ttl/5, 10*time.Second), 5*time.Minute)
	e.token, e.expires, e.refreshAt, e.err = tok, now.Add(ttl), now.Add(ttl-margin), nil
	return tok, nil
}

// authorizeToken completes a token exchange into h.
func (c *Client) authorizeToken(ctx context.Context, h http.Header, tr *tokenRequest) error {
	if tr == nil || !tr.auth.Exchanges() {
		return nil
	}
	tok, err := c.token(ctx, tr)
	if err != nil {
		return err
	}
	h.Set(tr.header, tr.prefix+tok)
	return nil
}

// serviceAccountKey is the JSON key file of a cloud service account.
type serviceAccountKey struct {
	Type         string `json:"type"`
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
	TokenURI     string `json:"token_uri"`
}

func authErr(format string, a ...any) error {
	return &TokenError{Class: outcome.UpstreamAuth, Detail: fmt.Sprintf(format, a...)}
}

func (c *Client) fetchToken(ctx context.Context, tr *tokenRequest) (string, time.Duration, error) {
	form := url.Values{}
	endpoint := tr.tokenURL
	var user, pass string
	switch tr.auth.Type {
	case config.AuthServiceAccount:
		var sa serviceAccountKey
		if err := json.Unmarshal([]byte(tr.key), &sa); err != nil {
			return "", 0, authErr("credential is not a service account key file")
		}
		if sa.ClientEmail == "" || sa.PrivateKey == "" {
			return "", 0, authErr("service account key file needs client_email and private_key")
		}
		if endpoint == "" {
			endpoint = sa.TokenURI
		}
		if endpoint == "" {
			return "", 0, authErr("no token_url in the dialect and no token_uri in the key file")
		}
		pk, err := parseRSAKey(sa.PrivateKey)
		if err != nil {
			return "", 0, authErr("service account private_key: %v", err)
		}
		aud := tr.audience
		if aud == "" {
			aud = endpoint
		}
		assertion, err := signJWT(pk, sa.PrivateKeyID, sa.ClientEmail, aud, tr.auth.Scope, time.Now())
		if err != nil {
			return "", 0, authErr("sign assertion: %v", err)
		}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
		form.Set("assertion", assertion)
	case config.AuthClientCredentials:
		id, secret, err := clientSecret(tr.key)
		if err != nil {
			return "", 0, authErr("%v", err)
		}
		form.Set("grant_type", "client_credentials")
		if tr.auth.Scope != "" {
			form.Set("scope", tr.auth.Scope)
		}
		if tr.audience != "" {
			form.Set("audience", tr.audience)
		}
		if tr.auth.ClientAuth == "basic" {
			user, pass = url.QueryEscape(id), url.QueryEscape(secret)
		} else {
			form.Set("client_id", id)
			form.Set("client_secret", secret)
		}
	default:
		return "", 0, fmt.Errorf("auth %s does not exchange tokens", tr.auth.Type)
	}

	ctx, cancel := context.WithTimeout(ctx, tokenFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, authErr("bad token URL")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", 0, &TokenError{Class: outcome.ConnectFailed, Detail: "token endpoint unreachable"}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody))
	if err != nil {
		return "", 0, &TokenError{Class: outcome.ConnectFailed, Detail: "token endpoint: read failed"}
	}
	var out struct {
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"`
		Error       string          `json:"error"`
	}
	_ = json.Unmarshal(data, &out)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", 0, &TokenError{Class: outcome.Overloaded, Detail: "token endpoint: HTTP 429"}
	case resp.StatusCode >= 500:
		return "", 0, &TokenError{Class: outcome.ConnectFailed, Detail: fmt.Sprintf("token endpoint: HTTP %d", resp.StatusCode)}
	case resp.StatusCode != http.StatusOK:
		// Only the OAuth error code: descriptions may echo the request.
		code := out.Error
		if code == "" || len(code) > 64 {
			code = "rejected"
		}
		return "", 0, authErr("token endpoint: HTTP %d %s", resp.StatusCode, code)
	case out.AccessToken == "":
		return "", 0, authErr("token endpoint: no access_token in the response")
	}
	return out.AccessToken, expiresIn(out.ExpiresIn), nil
}

// expiresIn reads expires_in (a number or a numeric string); a missing
// value is taken conservatively as five minutes.
func expiresIn(raw json.RawMessage) time.Duration {
	s := strings.Trim(string(raw), `"`)
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 5 * time.Minute
	}
	return time.Duration(n) * time.Second
}

// clientSecret reads a client_credentials credential: JSON
// {"client_id","client_secret"} or "id:secret".
func clientSecret(key string) (string, string, error) {
	if strings.HasPrefix(strings.TrimSpace(key), "{") {
		var v struct {
			ID     string `json:"client_id"`
			Secret string `json:"client_secret"`
		}
		if err := json.Unmarshal([]byte(key), &v); err != nil || v.ID == "" || v.Secret == "" {
			return "", "", errors.New(`credential must be {"client_id", "client_secret"} or id:secret`)
		}
		return v.ID, v.Secret, nil
	}
	id, secret, ok := strings.Cut(key, ":")
	if !ok || id == "" || secret == "" {
		return "", "", errors.New(`credential must be {"client_id", "client_secret"} or id:secret`)
	}
	return id, secret, nil
}

func parseRSAKey(s string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(s))
	if block == nil {
		return nil, errors.New("not PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("only RSA keys are supported")
		}
		return rk, nil
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

// signJWT builds an RS256 JWT bearer assertion (RFC 7523) valid for an hour.
func signJWT(pk *rsa.PrivateKey, kid, iss, aud, scope string, now time.Time) (string, error) {
	hdr := map[string]string{"alg": "RS256", "typ": "JWT"}
	if kid != "" {
		hdr["kid"] = kid
	}
	claims := map[string]any{"iss": iss, "aud": aud, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	if scope != "" {
		claims["scope"] = scope
	}
	enc := base64.RawURLEncoding
	h, _ := json.Marshal(hdr)
	c, _ := json.Marshal(claims)
	signing := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, pk, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}
