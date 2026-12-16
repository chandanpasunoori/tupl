package tupl

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/eval"
)

// API is what an application uses, embedded or remote: *Engine runs in the
// process, and client.Client talks to a server. Code written against API
// can switch between them.
type API interface {
	// Check reports whether c is allowed. A conditional answer, one that
	// rests on caveat context c doesn't give, is false: Decide tells it
	// from a denial.
	Check(ctx context.Context, c CheckRequest) (bool, error)
	// Decide answers c with Allowed, Denied or Conditional, and for
	// Conditional the caveat parameters c's context lacks.
	Decide(ctx context.Context, c CheckRequest) (Decision, error)
	CheckAll(ctx context.Context, cs ...CheckRequest) ([]bool, error)
	Explain(ctx context.Context, c CheckRequest) (bool, *Explanation, error)
	Grant(ctx context.Context, rels ...Relationship) (Token, error)
	Revoke(ctx context.Context, rels ...Relationship) (Token, error)
	Write(ctx context.Context, ops ...WriteOp) (Token, error)
	Read(ctx context.Context, f Filter) iter.Seq2[Relationship, error]
	Lookup(ctx context.Context, l LookupRequest) iter.Seq2[string, error]
	LookupSubjects(ctx context.Context, l SubjectsRequest) iter.Seq2[Subject, error]
	Expand(ctx context.Context, typ, id, rel string) (*Tree, error)
	ReadSchema(ctx context.Context) (string, Token, error)
	WriteSchema(ctx context.Context, text string, opts ...SchemaOption) (*SchemaResult, error)
	// Using returns a view whose reads have the given consistency.
	Using(c Consistency) API
}

// Explanation says why a check was decided.
type Explanation = eval.Explanation

// Decision is a check's answer, with what a conditional one lacks.
type Decision = eval.Decision

// Result is Allowed, Denied or Conditional.
type Result = eval.Result

// The results of a check.
const (
	Allowed     = eval.Allowed
	Denied      = eval.Denied
	Conditional = eval.Conditional
)

// Tree is the expansion of a relation or permission.
type Tree = eval.Tree

// ConsistencyMode is how fresh a read must be.
type ConsistencyMode int

const (
	// ModeLatest reads at a recent revision: the server's newest known one,
	// at most its max staleness old. The default.
	ModeLatest ConsistencyMode = iota
	// ModeAtLeast reads at the token's revision or a newer one.
	ModeAtLeast
	// ModeExact reads exactly at the token's revision.
	ModeExact
	// ModeFull reads at the head.
	ModeFull
)

// Consistency is how fresh a read must be; see Using.
type Consistency struct {
	mode  ConsistencyMode
	token Token
}

// Latest reads at a recent revision; it may miss the newest writes.
func Latest() Consistency { return Consistency{} }

// AtLeast reads at least as fresh as tok, so a read after a write sees it.
func AtLeast(tok Token) Consistency { return Consistency{ModeAtLeast, tok} }

// Exact reads exactly at tok's revision.
func Exact(tok Token) Consistency { return Consistency{ModeExact, tok} }

// Full reads at the head.
func Full() Consistency { return Consistency{mode: ModeFull} }

// Mode returns the consistency's mode.
func (c Consistency) Mode() ConsistencyMode { return c.mode }

// Token returns the token of AtLeast and Exact.
func (c Consistency) Token() Token { return c.token }

// Code is the kind of an error, as the server reports it.
type Code string

const (
	CodeCanceled           Code = "canceled"
	CodeUnknown            Code = "unknown"
	CodeInvalidArgument    Code = "invalid_argument"
	CodeDeadlineExceeded   Code = "deadline_exceeded"
	CodeNotFound           Code = "not_found"
	CodeAlreadyExists      Code = "already_exists"
	CodePermissionDenied   Code = "permission_denied"
	CodeResourceExhausted  Code = "resource_exhausted"
	CodeFailedPrecondition Code = "failed_precondition"
	CodeAborted            Code = "aborted"
	CodeUnimplemented      Code = "unimplemented"
	CodeInternal           Code = "internal"
	CodeUnavailable        Code = "unavailable"
	CodeUnauthenticated    Code = "unauthenticated"
)

// Headers the server sets on its responses.
const (
	// RequestIDHeader ties a response to the server's logs.
	RequestIDHeader = "Tupl-Request-Id"
	// ReasonHeader names the specific error, such as "precondition", when
	// a code covers several; see ReasonOf.
	ReasonHeader = "Tupl-Error-Reason"
)

// reasons maps each error the engine returns to a stable name and a code.
// Several share a code, so the name travels with the error.
var reasons = []struct {
	err    error
	reason string
	code   Code
}{
	{datastore.ErrInvalid, "invalid", CodeInvalidArgument},
	{ErrBadToken, "bad_token", CodeInvalidArgument},
	{datastore.ErrAlreadyExists, "already_exists", CodeAlreadyExists},
	{datastore.ErrSchemaChanged, "schema_changed", CodeAborted},
	{datastore.ErrPrecondition, "precondition", CodeFailedPrecondition},
	{datastore.ErrTooMany, "too_many", CodeFailedPrecondition},
	{datastore.ErrRevisionUnavailable, "revision_unavailable", CodeFailedPrecondition},
	{ErrFutureToken, "future_token", CodeFailedPrecondition},
	{ErrNoSchema, "no_schema", CodeFailedPrecondition},
	{ErrOrphans, "orphans", CodeFailedPrecondition},
	{eval.ErrCycle, "cycle", CodeFailedPrecondition},
	{eval.ErrMaxDepth, "max_depth", CodeResourceExhausted},
	{eval.ErrMaxWork, "max_work", CodeResourceExhausted},
}

// Error is an error from a server.
type Error struct {
	Code    Code
	Message string
	// Reason names the specific error when the server gave one; see
	// ReasonOf. errors.Is matches it against the engine's errors, such as
	// datastore.ErrPrecondition.
	Reason    string
	RequestID string
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("tupl: %s: %s", e.Code, e.Message)
	if e.RequestID != "" {
		msg += " (request " + e.RequestID + ")"
	}
	return msg
}

// Is reports whether e is the remote form of target, so the same errors.Is
// works for the embedded engine and a server.
func (e *Error) Is(target error) bool {
	switch target {
	case context.Canceled:
		return e.Code == CodeCanceled
	case context.DeadlineExceeded:
		return e.Code == CodeDeadlineExceeded
	}
	for _, r := range reasons {
		if r.err == target {
			return e.Reason == r.reason
		}
	}
	return false
}

// CodeOf returns the code of err: the server's code for an *Error, and the
// code the server would send for any other error. Errors the engine doesn't
// know, such as a datastore failure, are unavailable.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Code
	}
	switch {
	case errors.Is(err, context.Canceled):
		return CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return CodeDeadlineExceeded
	}
	for _, r := range reasons {
		if errors.Is(err, r.err) {
			return r.code
		}
	}
	return CodeUnavailable
}

// ReasonOf returns the stable name of the specific error err is, such as
// "precondition", "no_schema" or "already_exists", or "" if it has none.
func ReasonOf(err error) string {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Reason
	}
	for _, r := range reasons {
		if errors.Is(err, r.err) {
			return r.reason
		}
	}
	return ""
}
