package mapping

import (
	"fmt"
	"strings"

	"cel.dev/cel-go/cel"
)

// celCost bounds every expression evaluation.
const celCost = 100000

// Condition is a compiled boolean CEL expression.
type Condition struct {
	src  string
	prog cel.Program
}

func (c *Condition) String() string { return c.src }

var (
	requestEnv = mustEnv(
		cel.Variable("model", cel.StringType),         // upstream model name
		cel.Variable("logical_model", cel.StringType), // model the caller asked for
		cel.Variable("scene", cel.StringType),
		cel.Variable("caller", cel.StringType),
		cel.Variable("stream", cel.BoolType),
		cel.Variable("native", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("vars", cel.MapType(cel.StringType, cel.StringType)),
	)
	responseEnv = mustEnv(
		cel.Variable("status", cel.IntType),
		cel.Variable("body", cel.StringType),
		cel.Variable("header", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("stream", cel.BoolType),
	)
	eventEnv     = mustEnv(cel.Variable("event", cel.DynType))
	integrityEnv = mustEnv(
		cel.Variable("usage", cel.MapType(cel.StringType, cel.IntType)),
		cel.Variable("features", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("target", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("response", cel.MapType(cel.StringType, cel.DynType)),
	)
)

func mustEnv(opts ...cel.EnvOption) *cel.Env {
	env, err := cel.NewEnv(opts...)
	if err != nil {
		panic(err)
	}
	return env
}

func compile(env *cel.Env, src string) (*Condition, error) {
	ast, iss := env.Compile(src)
	if iss.Err() != nil {
		return nil, fmt.Errorf("condition %q: %w", src, iss.Err())
	}
	if ast.OutputType() != cel.BoolType {
		return nil, fmt.Errorf("condition %q must be a boolean", src)
	}
	prog, err := env.Program(ast, cel.CostLimit(celCost), cel.InterruptCheckFrequency(100))
	if err != nil {
		return nil, fmt.Errorf("condition %q: %w", src, err)
	}
	return &Condition{src: src, prog: prog}, nil
}

// CompileRequest compiles a condition over the request (op "when").
func CompileRequest(src string) (*Condition, error) { return compile(requestEnv, src) }

// CompileResponse compiles a condition over an upstream response (error rules).
func CompileResponse(src string) (*Condition, error) { return compile(responseEnv, src) }

// CompileIntegrity compiles an integrity rule over a successful response:
// usage, features, target and response (see IntegrityVars).
func CompileIntegrity(src string) (*Condition, error) { return compile(integrityEnv, src) }

// IntegrityVars are the inputs of integrity rules.
type IntegrityVars struct {
	// Usage: input, output, cached_input, cache_write (0 when unknown).
	Usage map[string]int64
	// Features: images, audios, videos, files, messages (ints) and
	// stream, json, tools (bools).
	Features map[string]any
	// Target: name, provider, model.
	Target map[string]string
	// Response: status (int), headers (lower-case keys).
	Response map[string]any
}

// EvalIntegrity evaluates an integrity rule.
func (c *Condition) EvalIntegrity(v IntegrityVars) (bool, error) {
	return c.eval(map[string]any{"usage": v.Usage, "features": v.Features, "target": orEmpty(v.Target), "response": v.Response})
}

// CompileEvent compiles a condition over one parsed stream event (`event`).
func CompileEvent(src string) (*Condition, error) { return compile(eventEnv, src) }

// EvalEvent evaluates an event condition over a JSON value decoded with
// encoding/json defaults (numbers as float64). A missing field is an error.
func (c *Condition) EvalEvent(event any) (bool, error) {
	return c.eval(map[string]any{"event": event})
}

// RequestVars are the inputs of request conditions.
type RequestVars struct {
	Model, LogicalModel, Scene, Caller string
	Stream                             bool
	Native, Vars                       map[string]string
}

// ResponseVars are the inputs of error rules. Header keys are lower case.
type ResponseVars struct {
	Status int
	Body   string
	Header map[string]string
	Stream bool
}

func (c *Condition) eval(vars map[string]any) (bool, error) {
	out, _, err := c.prog.Eval(vars)
	if err != nil {
		return false, fmt.Errorf("condition %q: %w", c.src, err)
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("condition %q: not a boolean", c.src)
	}
	return b, nil
}

func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// EvalRequest evaluates a request condition.
func (c *Condition) EvalRequest(v RequestVars) (bool, error) {
	return c.eval(map[string]any{
		"model": v.Model, "logical_model": v.LogicalModel, "scene": v.Scene, "caller": v.Caller,
		"stream": v.Stream, "native": orEmpty(v.Native), "vars": orEmpty(v.Vars),
	})
}

// EvalResponse evaluates an error rule.
func (c *Condition) EvalResponse(v ResponseVars) (bool, error) {
	return c.eval(map[string]any{"status": int64(v.Status), "body": v.Body, "header": orEmpty(v.Header), "stream": v.Stream})
}

// LowerHeader flattens HTTP headers for ResponseVars.
func LowerHeader(h map[string][]string) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[strings.ToLower(k)] = strings.Join(v, ", ")
	}
	return out
}
