// Package ingress lets callers that speak a private request/response format
// use ZevRoute without changing their client (design §3.5).
//
// A Codec converts the caller's request into an OpenAI Chat Completions
// request plus routing metadata, and converts the gateway's result back into
// the caller's format, error types included. Codecs are code, registered
// from an init function in a build that also links app/gateway:
//
//	func init() { ingress.Register(myCodec{}) }
//
// The gateway serves each registered codec at POST /v1/ingress/<name>, behind
// the same caller authentication as /v1/chat/completions. Codec requests are
// always buffered: a codec cannot stream.
package ingress

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Request is a decoded caller request.
type Request struct {
	// Body is an OpenAI Chat Completions request. "stream" is ignored.
	Body []byte
	// Scene is required: the routing key, as X-ZR-Scene would give it.
	Scene string
	// RequestID, RouteKey and Deadline are optional and behave like the
	// X-ZR-Request-Id, X-ZR-Route-Key and X-ZR-Deadline headers.
	RequestID string
	RouteKey  string
	Deadline  time.Time
}

// Result is what the gateway produced for a decoded request.
type Result struct {
	// Status is the HTTP status the gateway would have returned.
	Status int
	// Body is an OpenAI chat.completion object when Error is nil.
	Body []byte
	// Error is set when the request failed.
	Error *Error
	// RequestID is the gateway's request id (also in X-ZR-Request-Id).
	RequestID string
	// Target and Fallback describe who served the request (as the X-ZR-Target
	// and X-ZR-Fallback headers).
	Target   string
	Fallback bool
}

// Error is a gateway failure in the gateway's own terms; codecs map Code to
// the caller's error types.
type Error struct {
	Code      string // e.g. invalid_request, routes_exhausted, upstream_timeout
	Message   string
	Retryable bool
}

// Codec converts one private format.
type Codec interface {
	// Name is the path segment: /v1/ingress/<name>.
	Name() string
	// Decode converts the caller's request. A returned error is a caller
	// error; the gateway passes it to Encode as code invalid_request.
	Decode(r *http.Request, body []byte) (Request, error)
	// Encode writes the response in the caller's format. It is called once
	// for every request, also when Decode failed.
	Encode(w http.ResponseWriter, res Result)
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

var (
	mu     sync.RWMutex
	codecs = map[string]Codec{}
)

// Register adds a codec. It panics on an invalid or duplicate name, so a
// broken build fails at start-up rather than at request time.
func Register(c Codec) {
	mu.Lock()
	defer mu.Unlock()
	name := c.Name()
	if !namePattern.MatchString(name) {
		panic(fmt.Sprintf("ingress: invalid codec name %q", name))
	}
	if _, dup := codecs[name]; dup {
		panic(fmt.Sprintf("ingress: codec %q registered twice", name))
	}
	codecs[name] = c
}

// Lookup returns a registered codec.
func Lookup(name string) (Codec, bool) {
	mu.RLock()
	defer mu.RUnlock()
	c, ok := codecs[name]
	return c, ok
}

// Names lists registered codecs, sorted.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(codecs))
	for n := range codecs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
