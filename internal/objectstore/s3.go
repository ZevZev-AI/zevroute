// Package objectstore puts preprocessed media where upstreams can read it
// (design §12 ObjectStore). The reference implementation speaks the S3 API
// with SigV4, which most object stores accept.
package objectstore

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/sigv4"
)

// Store holds objects.
type Store interface {
	// Put stores size bytes from body; sha256hex is their SHA-256, so the
	// body streams without being buffered for signing.
	Put(ctx context.Context, key, contentType string, body io.Reader, size int64, sha256hex string) error
	// SignedURL returns an HTTPS URL that reads key until ttl elapses.
	SignedURL(key string, ttl time.Duration) (string, error)
	// URI is the store-native reference (s3://bucket/key by default).
	URI(key string) string
}

// Resolver resolves a credential reference.
type Resolver func(ref string) (string, error)

// S3 is an S3-compatible bucket.
type S3 struct {
	spec    config.ObjectStore
	base    *url.URL
	resolve Resolver
	HTTP    *http.Client
	Now     func() time.Time
}

// NewS3 builds a store from a compiled spec.
func NewS3(c *config.CObjectStore, resolve Resolver) *S3 {
	return &S3{spec: c.Spec, base: c.Endpoint, resolve: resolve, HTTP: &http.Client{Timeout: 60 * time.Second}, Now: time.Now}
}

func (s *S3) signer() (sigv4.Signer, error) {
	ak, err := s.resolve(s.spec.AccessKey.Ref)
	if err != nil {
		return sigv4.Signer{}, fmt.Errorf("object store access key: %w", err)
	}
	sk, err := s.resolve(s.spec.SecretKey.Ref)
	if err != nil {
		return sigv4.Signer{}, fmt.Errorf("object store secret key: %w", err)
	}
	region := s.spec.Region
	if region == "" {
		region = "us-east-1"
	}
	return sigv4.Signer{AccessKey: ak, SecretKey: sk, Region: region, Service: "s3"}, nil
}

func (s *S3) fullKey(key string) string { return strings.TrimPrefix(s.spec.Prefix+key, "/") }

func (s *S3) objectURL(key string) *url.URL {
	u := *s.base
	k := s.fullKey(key)
	if s.spec.PathStyle {
		u.Path = "/" + s.spec.Bucket + "/" + k
	} else {
		u.Host = s.spec.Bucket + "." + u.Host
		u.Path = "/" + k
	}
	return &u
}

// Put implements Store.
func (s *S3) Put(ctx context.Context, key, contentType string, body io.Reader, size int64, sha256hex string) error {
	sg, err := s.signer()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.objectURL(key).String(), io.NopCloser(body))
	if err != nil {
		return err
	}
	req.ContentLength = size
	if size == 0 {
		req.Body = http.NoBody
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	sg.Sign(req, sha256hex, s.Now())
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("object store put: HTTP %d: %s", resp.StatusCode, msg)
	}
	return nil
}

// SignedURL implements Store.
func (s *S3) SignedURL(key string, ttl time.Duration) (string, error) {
	sg, err := s.signer()
	if err != nil {
		return "", err
	}
	return sg.Presign(http.MethodGet, s.objectURL(key), ttl, s.Now()), nil
}

// URI implements Store.
func (s *S3) URI(key string) string {
	prefix := s.spec.URIPrefix
	if prefix == "" {
		prefix = "s3://" + s.spec.Bucket + "/"
	}
	return prefix + s.fullKey(key)
}
