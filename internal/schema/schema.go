// Package schema checks model output against the caller's JSON Schema
// (design §4.4 schema_mismatch) and lowers schemas for upstreams that accept
// only part of the language (dialect schema_lowering).
//
// Reports never carry output values: a failure names the schema location,
// the keyword and, for required, the missing property names (all of which
// come from the schema).
package schema

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// Check results.
const (
	OK          = "ok"
	Mismatch    = "mismatch"
	NotJSON     = "not_json"
	Unsupported = "unsupported"
	Skipped     = "skipped"
)

// Modes of a scene's output.schema.
const (
	ModeOff     = "off"
	ModeObserve = "observe"
	ModeEnforce = "enforce"
)

// MaxSchemaBytes bounds a schema the gateway compiles.
const MaxSchemaBytes = 256 << 10

// Error is one validation failure, free of output values.
type Error struct {
	// Path is the JSON pointer of the failing keyword within the schema.
	Path    string   `json:"schema_path"`
	Keyword string   `json:"keyword"`
	Missing []string `json:"missing,omitempty"`
}

// Report is the result of checking one output.
type Report struct {
	Result string  `json:"result"`
	Errors []Error `json:"errors,omitempty"`
	// Reason explains skipped and unsupported results (e.g. "stream").
	Reason string `json:"reason,omitempty"`
}

// Schema is a compiled caller schema.
type Schema struct {
	s *jsonschema.Schema
}

const resource = "mem:///output.json"

type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external reference %s is not loaded", url)
}

// Compile compiles raw (a JSON Schema document, 2020-12 unless $schema says
// otherwise). External references are never fetched.
func Compile(raw json.RawMessage) (*Schema, error) {
	if len(raw) > MaxSchemaBytes {
		return nil, errors.New("schema too large")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(noLoader{})
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource(resource, doc); err != nil {
		return nil, err
	}
	s, err := c.Compile(resource)
	if err != nil {
		return nil, err
	}
	return &Schema{s: s}, nil
}

// Check validates text (an answer, optionally inside one ```json fence)
// and reports at most maxErrors failures (default 3).
func (s *Schema) Check(text string, maxErrors int) Report {
	if maxErrors <= 0 {
		maxErrors = 3
	}
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(StripFence(text)))
	if err != nil {
		return Report{Result: NotJSON}
	}
	err = s.s.Validate(v)
	if err == nil {
		return Report{Result: OK}
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return Report{Result: Unsupported, Reason: "validator"}
	}
	r := Report{Result: Mismatch}
	leaves(ve, maxErrors, &r.Errors)
	return r
}

func leaves(e *jsonschema.ValidationError, max int, out *[]Error) {
	if len(*out) >= max {
		return
	}
	if len(e.Causes) == 0 {
		item := Error{Path: pointer(e.SchemaURL), Keyword: strings.Join(e.ErrorKind.KeywordPath(), "/")}
		switch k := e.ErrorKind.(type) {
		case *kind.Required:
			item.Missing = append([]string(nil), k.Missing...)
		case *kind.FalseSchema:
			item.Keyword = "false"
		}
		*out = append(*out, item)
		return
	}
	for _, c := range e.Causes {
		leaves(c, max, out)
	}
}

func pointer(url string) string {
	if i := strings.IndexByte(url, '#'); i >= 0 {
		if p := url[i+1:]; p != "" {
			return p
		}
	}
	return "/"
}

// StripFence tolerates a single surrounding ```json fence.
func StripFence(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") && strings.HasSuffix(s, "```") && len(s) >= 6 {
		s = strings.TrimSuffix(strings.TrimPrefix(s, "```"), "```")
		s = strings.TrimPrefix(s, "json")
	}
	return strings.TrimSpace(s)
}

// Cache holds compiled schemas by content hash; requests in one scene
// usually repeat a handful of schemas.
type Cache struct {
	mu    sync.Mutex
	max   int
	order *list.List
	items map[[32]byte]*list.Element
}

type entry struct {
	key [32]byte
	s   *Schema
	err error
}

// NewCache returns a cache of at most max schemas (default 512).
func NewCache(max int) *Cache {
	if max <= 0 {
		max = 512
	}
	return &Cache{max: max, order: list.New(), items: map[[32]byte]*list.Element{}}
}

// Get compiles raw or returns the cached result (compile errors included).
func (c *Cache) Get(raw json.RawMessage) (*Schema, error) {
	key := sha256.Sum256(raw)
	c.mu.Lock()
	if el, ok := c.items[key]; ok {
		c.order.MoveToFront(el)
		e := el.Value.(*entry)
		c.mu.Unlock()
		return e.s, e.err
	}
	c.mu.Unlock()
	s, err := Compile(raw)
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		e := el.Value.(*entry)
		return e.s, e.err
	}
	c.items[key] = c.order.PushFront(&entry{key: key, s: s, err: err})
	for c.order.Len() > c.max {
		old := c.order.Back()
		c.order.Remove(old)
		delete(c.items, old.Value.(*entry).key)
	}
	return s, err
}
