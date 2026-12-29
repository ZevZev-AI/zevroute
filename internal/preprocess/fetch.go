package preprocess

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// publicAddr reports whether ip may be fetched without allow_private.
func publicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !cgnat.Contains(ip)
}

// fetcher downloads media with SSRF protection: only http(s), only allowed
// hosts, and (unless allowPrivate) only public addresses — checked on the
// connected address, so DNS rebinding and redirects cannot get around it.
type fetcher struct {
	client       *http.Client
	allowedHosts []string
}

func newFetcher(allowedHosts []string, allowPrivate bool) *fetcher {
	f := &fetcher{allowedHosts: allowedHosts}
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			if allowPrivate {
				return nil
			}
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !publicAddr(ap.Addr()) {
				return fmt.Errorf("media address %s is not public", address)
			}
			return nil
		},
	}
	tr := &http.Transport{
		Proxy: nil, DialContext: dialer.DialContext, ForceAttemptHTTP2: true,
		MaxIdleConns: 64, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second,
	}
	f.client = &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		return f.checkURL(req.URL)
	}}
	return f
}

func (f *fetcher) checkURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("media URL scheme %q is not allowed", u.Scheme)
	}
	if u.User != nil {
		return errors.New("media URL must not carry credentials")
	}
	if len(f.allowedHosts) == 0 {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	for _, pat := range f.allowedHosts {
		if ok, _ := path.Match(strings.ToLower(pat), host); ok {
			return nil
		}
	}
	return fmt.Errorf("media host %s is not in allowed_hosts", host)
}

// errTooLarge marks a size limit.
var errTooLarge = errors.New("media too large")

// ErrMediaTooLarge ends a request whose media is over a pipeline's limits
// when the pipeline checks sizes up front (limits.probe_size).
var ErrMediaTooLarge = errors.New("media_too_large")

// probe asks an http(s) asset's size with a one-byte ranged GET. ok is
// false when the size cannot be told (no length, errors): the caller goes
// ahead as if no probe had run.
func (f *fetcher) probe(ctx context.Context, ref string) (size int64, ok bool) {
	u, err := url.Parse(ref)
	if err != nil || f.checkURL(u) != nil {
		return 0, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	switch resp.StatusCode {
	case http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		return totalOf(resp.Header.Get("Content-Range"))
	case http.StatusOK:
		if resp.ContentLength >= 0 {
			return resp.ContentLength, true
		}
	}
	return 0, false
}

// totalOf reads the complete length of a Content-Range header
// ("bytes 0-0/1234" or "bytes */1234").
func totalOf(cr string) (int64, bool) {
	_, total, ok := strings.Cut(cr, "/")
	if !ok || total == "*" {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64)
	return n, err == nil && n >= 0
}

// dataSize is a data URL's decoded size (estimated from its length).
func dataSize(ref string) int64 {
	_, payload, _ := strings.Cut(ref, ",")
	pad := len(payload) - len(strings.TrimRight(payload, "="))
	return int64(len(payload)/4*3 - pad)
}

// load returns an asset's bytes and MIME type.
func (f *fetcher) load(ctx context.Context, ref string, max int64) ([]byte, string, error) {
	if strings.HasPrefix(ref, "data:") {
		return decodeDataURL(ref, max)
	}
	body, ctype, err := f.open(ctx, ref, max)
	if err != nil {
		return nil, "", err
	}
	defer body.Close()
	data, err := readLimited(body, max)
	if err != nil {
		return nil, "", fmt.Errorf("fetch %s: %w", redacted(ref), err)
	}
	return data, sniffMIME(ctype, data), nil
}

// open starts downloading an http(s) asset; the caller reads at most max
// bytes. ctype is the response's media type.
func (f *fetcher) open(ctx context.Context, ref string, max int64) (io.ReadCloser, string, error) {
	u, err := url.Parse(ref)
	if err != nil {
		return nil, "", fmt.Errorf("media URL: %w", err)
	}
	if err := f.checkURL(u); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch %s: %w", u.Redacted(), err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, "", fmt.Errorf("fetch %s: HTTP %d", u.Redacted(), resp.StatusCode)
	}
	if resp.ContentLength > max {
		resp.Body.Close()
		return nil, "", errTooLarge
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return resp.Body, mt, nil
}

func redacted(ref string) string {
	if u, err := url.Parse(ref); err == nil {
		return u.Redacted()
	}
	return "media"
}

// readLimited reads r to the end, failing past max bytes.
func readLimited(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, errTooLarge
	}
	return data, nil
}

// sniffMIME keeps a specific declared type and otherwise detects one from
// the first bytes.
func sniffMIME(declared string, head []byte) string {
	if declared != "" && declared != "application/octet-stream" && declared != "binary/octet-stream" {
		return declared
	}
	mt := http.DetectContentType(head)
	if i := strings.IndexByte(mt, ';'); i > 0 {
		mt = mt[:i]
	}
	return mt
}

func decodeDataURL(ref string, max int64) ([]byte, string, error) {
	meta, payload, ok := strings.Cut(strings.TrimPrefix(ref, "data:"), ",")
	if !ok || !strings.HasSuffix(meta, ";base64") {
		return nil, "", errors.New("data URL must be base64")
	}
	if int64(base64.StdEncoding.DecodedLen(len(payload))) > max+3 {
		return nil, "", errTooLarge
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, "", fmt.Errorf("data URL: %w", err)
	}
	if int64(len(data)) > max {
		return nil, "", errTooLarge
	}
	return data, strings.TrimSuffix(meta, ";base64"), nil
}
