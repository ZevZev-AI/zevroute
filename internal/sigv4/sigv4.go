// Package sigv4 implements AWS Signature Version 4: for S3-compatible
// object stores and for upstreams whose dialect uses auth type sigv4.
package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// UnsignedPayload is the payload hash for presigned URLs.
const UnsignedPayload = "UNSIGNED-PAYLOAD"

// Signer implements AWS Signature Version 4, which S3-compatible stores
// (S3, MinIO, R2, GCS interoperability, OSS and others) and AWS service
// APIs accept.
type Signer struct {
	AccessKey string
	SecretKey string
	// SessionToken is sent as x-amz-security-token (temporary credentials).
	SessionToken string
	Region       string
	Service      string // "s3", "bedrock", ...
}

// EmptyPayload is the payload hash of an empty body.
const EmptyPayload = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// uriEncode is RFC 3986 encoding as SigV4 wants it; "/" is kept in paths.
func uriEncode(s string, path bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && path:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k, false)+"="+uriEncode(v, false))
		}
	}
	return strings.Join(parts, "&")
}

func (s Signer) scope(t time.Time) string {
	return t.Format("20060102") + "/" + s.Region + "/" + s.Service + "/aws4_request"
}

func (s Signer) signature(t time.Time, canonical string) string {
	toSign := "AWS4-HMAC-SHA256\n" + t.Format("20060102T150405Z") + "\n" + s.scope(t) + "\n" + hashHex(canonical)
	k := hmacSHA256([]byte("AWS4"+s.SecretKey), t.Format("20060102"))
	k = hmacSHA256(k, s.Region)
	k = hmacSHA256(k, s.Service)
	k = hmacSHA256(k, "aws4_request")
	return hex.EncodeToString(hmacSHA256(k, toSign))
}

// Sign adds an Authorization header to r. payloadHash is the hex SHA-256 of
// the body (or UnsignedPayload). Host and x-amz-date (and, for S3,
// x-amz-content-sha256) are set and signed along with every x-amz-* header
// and Content-Type.
//
// S3 signs the path as sent. Other services sign each path segment encoded
// twice, so the path is first sent strictly encoded (":" as %3A, as AWS
// SDKs do) and that form is encoded again.
func (s Signer) Sign(r *http.Request, payloadHash string, t time.Time) {
	t = t.UTC()
	r.Header.Set("x-amz-date", t.Format("20060102T150405Z"))
	if s.Service == "s3" {
		r.Header.Set("x-amz-content-sha256", payloadHash)
	}
	if s.SessionToken != "" {
		r.Header.Set("x-amz-security-token", s.SessionToken)
	}
	path := r.URL.EscapedPath()
	if s.Service != "s3" {
		path = strictPath(r.URL.Path)
		r.URL.RawPath = path
	}
	if path == "" {
		path = "/"
	}
	headers := map[string]string{"host": r.URL.Host}
	for k, vs := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "content-type" || lk == "range" || lk == "content-md5" {
			headers[lk] = strings.TrimSpace(strings.Join(vs, ","))
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{r.Method, uriEncode(path, true), canonicalQuery(r.URL.Query()), canonHeaders.String(), signed, payloadHash}, "\n")
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.AccessKey, s.scope(t), signed, s.signature(t, canonical)))
}

// strictPath encodes each segment of a decoded path with RFC 3986
// unreserved characters only.
func strictPath(p string) string {
	if p == "" {
		return "/"
	}
	return uriEncode(p, true)
}

// Presign returns a URL for method on u valid for ttl, signing only Host.
func (s Signer) Presign(method string, u *url.URL, ttl time.Duration, t time.Time) string {
	t = t.UTC()
	q := u.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", s.AccessKey+"/"+s.scope(t))
	q.Set("X-Amz-Date", t.Format("20060102T150405Z"))
	q.Set("X-Amz-Expires", fmt.Sprint(int(ttl.Seconds())))
	q.Set("X-Amz-SignedHeaders", "host")
	canonical := strings.Join([]string{method, uriEncode(u.EscapedPath(), true), canonicalQuery(q), "host:" + u.Host + "\n", "host", UnsignedPayload}, "\n")
	out := *u
	out.RawQuery = canonicalQuery(q) + "&X-Amz-Signature=" + s.signature(t, canonical)
	return out.String()
}
