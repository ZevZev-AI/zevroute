// Package outcome is the single classification table for upstream attempts.
// Retry, fallback, replay, breaker accounting and HTTP status are all derived
// from it; adapters only map raw errors onto a Class.
package outcome

import "net/http"

// Class is the result category of one attempt.
type Class string

const (
	OK            Class = "ok"
	Skipped       Class = "skipped"
	ConnectFailed Class = "connect_failed"
	Overloaded    Class = "overloaded"
	Unavailable   Class = "unavailable"
	Timeout       Class = "timeout"
	Broken        Class = "broken"
	InvalidOutput Class = "invalid_output"
	// SchemaMismatch: valid JSON that does not satisfy the caller's schema
	// (scene output.schema: enforce).
	SchemaMismatch  Class = "schema_mismatch"
	UpstreamAuth    Class = "upstream_auth"
	ContentFiltered Class = "content_filtered"
	RequestInvalid  Class = "request_invalid"
	StreamBroken    Class = "stream_broken"
	Cancelled       Class = "cancelled"
)

// Submission describes what the upstream may have done with the request.
type Submission int

const (
	// NotSubmitted: provably never reached the upstream.
	NotSubmitted Submission = iota
	// Rejected: the upstream answered and definitely produced nothing.
	Rejected
	// DefiniteFailure: submitted and the upstream reported a failure.
	DefiniteFailure
	// Unknown: submitted and the result is unknown (may still be generated).
	Unknown
	// Delivered: bytes already reached the client.
	Delivered
)

type spec struct {
	submission    Submission
	countsFailure bool
	terminal      bool // never moves to another candidate
	status        int
}

var table = map[Class]spec{
	OK:              {submission: Delivered, status: http.StatusOK},
	Skipped:         {submission: NotSubmitted},
	ConnectFailed:   {submission: NotSubmitted, countsFailure: true, status: http.StatusBadGateway},
	Overloaded:      {submission: Rejected, countsFailure: true, status: http.StatusServiceUnavailable},
	Unavailable:     {submission: DefiniteFailure, countsFailure: true, status: http.StatusBadGateway},
	Timeout:         {submission: Unknown, countsFailure: true, status: http.StatusGatewayTimeout},
	Broken:          {submission: Unknown, countsFailure: true, status: http.StatusBadGateway},
	InvalidOutput:   {submission: DefiniteFailure, countsFailure: true, status: http.StatusBadGateway},
	SchemaMismatch:  {submission: DefiniteFailure, countsFailure: true, status: http.StatusBadGateway},
	UpstreamAuth:    {submission: Rejected, countsFailure: true, status: http.StatusBadGateway},
	ContentFiltered: {submission: Rejected, status: http.StatusUnprocessableEntity},
	RequestInvalid:  {submission: Rejected, terminal: true, status: http.StatusBadRequest},
	StreamBroken:    {submission: Delivered, countsFailure: true, terminal: true},
	Cancelled:       {submission: Unknown, terminal: true, status: 499},
}

// Known reports whether c is a valid class name (used by config validation).
func Known(c Class) bool { _, ok := table[c]; return ok }

// SubmissionOf returns the submission state implied by c.
func SubmissionOf(c Class) Submission { return table[c].submission }

// CountsFailure reports whether c is a failure sample for circuit breakers.
// This is the only "counts toward health" predicate in the system.
func CountsFailure(c Class) bool { return table[c].countsFailure }

// Terminal reports whether c always ends the request.
func Terminal(c Class) bool { return table[c].terminal }

// HTTPStatus is the status returned to the caller when c is the final outcome.
func HTTPStatus(c Class) int {
	if s := table[c].status; s != 0 {
		return s
	}
	return http.StatusBadGateway
}

// Replay is the scene-level replay policy.
type Replay string

const (
	ReplayFull          Replay = "full"
	ReplayDefiniteOnly  Replay = "definite_only"
	ReplayPreSubmitOnly Replay = "pre_submit_only"
)

// Semantics is the provider-level submission semantics.
type Semantics string

const (
	Stateless  Semantics = "stateless"
	BilledOnce Semantics = "billed_once"
	CreatesJob Semantics = "creates_job"
)

func rank(r Replay) int {
	switch r {
	case ReplayFull:
		return 2
	case ReplayDefiniteOnly:
		return 1
	default:
		return 0
	}
}

// Effective tightens the scene replay policy by the provider semantics.
func Effective(scene Replay, sem Semantics) Replay {
	limit := ReplayFull
	switch sem {
	case BilledOnce:
		limit = ReplayDefiniteOnly
	case CreatesJob:
		limit = ReplayPreSubmitOnly
	}
	if rank(scene) < rank(limit) {
		return scene
	}
	return limit
}

// MayReplay reports whether a request whose attempt ended with c may be sent
// again (to the same or another target) under policy r.
func MayReplay(c Class, r Replay) bool {
	switch SubmissionOf(c) {
	case NotSubmitted, Rejected:
		return true
	case DefiniteFailure:
		return r != ReplayPreSubmitOnly
	case Unknown:
		return r == ReplayFull
	default:
		return false
	}
}
