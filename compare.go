package tupl

import (
	"context"

	"github.com/chandanpasunoori/tupl/eval"
)

// Outcome is how tupl's answer to a check compares with another system's
// answer to the same question.
type Outcome string

const (
	Agree      Outcome = "agree"
	TuplAllows Outcome = "tupl_allows" // tupl allows what the other system denies
	TuplDenies Outcome = "tupl_denies" // tupl denies what the other system allows
	Errored    Outcome = "error"       // tupl failed to answer
)

// CompareOutcome compares tupl's answer, allowed or err, with legacy.
func CompareOutcome(allowed bool, err error, legacy bool) Outcome {
	switch {
	case err != nil:
		return Errored
	case allowed == legacy:
		return Agree
	case allowed:
		return TuplAllows
	}
	return TuplDenies
}

// ComparedWith returns the request carrying another system's decision for
// the same question, such as the system tupl replaces. tupl's answer doesn't
// change; the comparison is reported: by a server in its metrics and
// decision log, by an Engine to WithComparisons.
func (c CheckRequest) ComparedWith(legacyAllowed bool) CheckRequest {
	c.Legacy = &legacyAllowed
	return c
}

// Comparison is one check that carried another system's decision.
type Comparison struct {
	Request CheckRequest
	// Allowed is tupl's answer, and Err its error.
	Allowed bool
	Err     error
	Outcome Outcome
	cause   func(context.Context) (string, *Explanation, error)
}

// Cause explains tupl's answer at the revision it was given at, and words
// its cause as eval.Evaluator.Cause does. It costs another evaluation, so
// call it only for the comparisons you keep. It returns Err when the check
// failed.
func (c Comparison) Cause(ctx context.Context) (string, *Explanation, error) {
	if c.cause == nil {
		return "", nil, c.Err
	}
	return c.cause(ctx)
}

// WithComparisons calls fn after each check whose request carries another
// system's decision (see CheckRequest.ComparedWith), on the goroutine that
// made the check, before the check returns. Keep fn quick.
func WithComparisons(fn func(context.Context, Comparison)) Option {
	return func(z *Engine) { z.compare = fn }
}

// compared reports a check to the WithComparisons function, if there is one
// and the request carries another system's decision. ev is the evaluator
// that answered it, nil if none did.
func (z *Engine) compared(ctx context.Context, ev *eval.Evaluator, c CheckRequest, allowed bool, err error) {
	if z.compare == nil || c.Legacy == nil {
		return
	}
	cmp := Comparison{Request: c, Allowed: allowed, Err: err, Outcome: CompareOutcome(allowed, err, *c.Legacy)}
	if err == nil && ev != nil {
		cmp.cause = func(ctx context.Context) (string, *Explanation, error) {
			_, cause, exp, err := ev.Cause(ctx, c.request())
			return cause, exp, err
		}
	}
	z.compare(ctx, cmp)
}
