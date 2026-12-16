package migrate

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"time"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/eval"
)

var (
	// ErrControl means the control run didn't find the differences it must:
	// the comparison couldn't have failed, so its report proves nothing.
	ErrControl = errors.New("the control failed")
	// ErrDisagree means the server a snapshot was read from answered some
	// sampled records differently from the snapshot.
	ErrDisagree = errors.New("the snapshot and the server disagree")
)

// compareOutcome compares tupl's answer with a record's. Tests replace it
// with a broken one, which the control must catch.
var compareOutcome = tupl.CompareOutcome

// refresh is how many checks one evaluator answers before a new one is
// made, which bounds its memo.
const refresh = 1000

// crossBatch is how many records one cross-check request carries.
const crossBatch = 100

// ReplayOptions control Replay.
type ReplayOptions struct {
	// Name names the records in the report.
	Name string
	// Examples is how many examples each group keeps. Default 3.
	Examples int
	// CrossCheck is how many checked records, drawn at random, are checked
	// on the server a snapshot was read from as well, at its revision.
	// Default 100; negative for none. Other sources have no server.
	CrossCheck int
	// Seed seeds that draw.
	Seed uint64
	// Now is the moment every record is checked at, for expirations.
	// Default: when the replay starts. The server a cross-check asks judges
	// at its own time, so set Now only without one.
	Now time.Time
}

type sampled struct {
	rec     Record
	allowed bool
}

// Replay checks each record against src, a snapshot, and reports where
// tupl's answer differs from the record's, grouped by cause. Records are
// read as they come, never all at once.
//
// The control always runs with it: the same records against src with
// every permission stripped, where every record the other system allowed
// must differ, and no other. It fails, with ErrControl, when they don't,
// and when no record that tupl could check was allowed, since then a
// working tupl and an empty one look the same. A cross-check that
// disagrees fails with ErrDisagree. Either way the report is returned
// too, but it proves nothing.
func Replay(ctx context.Context, src *Source, records iter.Seq2[Record, error], o ReplayOptions) (*Report, error) {
	if src.listing != nil {
		return nil, fmt.Errorf("%s is a listing; replay needs a schema and relationships", src.Name)
	}
	if o.Examples == 0 {
		o.Examples = 3
	}
	if o.CrossCheck == 0 {
		o.CrossCheck = 100
	}
	ctrl, err := src.stripped(ctx)
	if err != nil {
		return nil, err
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	ctx = tupl.WithNow(ctx, o.Now)
	rep := &Report{Kind: "replay", A: o.Name, B: src.Name, Now: o.Now.UTC()}
	g := newGroups(o.Examples)
	// The control is tallied through exactly the code that builds the
	// report, into a report of its own, so that a fault in counting or
	// grouping differences fails the control too.
	ctrlRep, cg := &Report{}, newGroups(0)
	rng := rand.New(rand.NewPCG(o.Seed, o.Seed))
	var sample []sampled
	var ev, cev *eval.Evaluator
	checked := 0
	for rec, err := range records {
		if err != nil {
			return nil, err
		}
		if rep.Total%refresh == 0 {
			if ev, err = src.evaluator(ctx); err != nil {
				return nil, err
			}
			if cev, err = ctrl.evaluator(ctx); err != nil {
				return nil, err
			}
		}
		rep.Total++
		req := request(rec.Check)
		ex := Example{Line: rec.Line, Subject: req.Subject.String(), Resource: req.Resource.String()}
		res, err := ev.Check(ctx, req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			rep.Errors++
			g.add(Failed, req.Resource.Type, req.Permission, errorKind(err), "", ex)
			continue
		}
		allowed := res == eval.Allowed
		checked++

		if rec.Allowed {
			rep.Control.Expected++
		}
		if cres, err := cev.Check(ctx, req); err != nil {
			ctrlRep.Errors++
		} else {
			tally(ctrlRep, cg, rec, cres == eval.Allowed, func() string { return "" }, ex)
		}

		if src.Server != nil && o.CrossCheck > 0 {
			if len(sample) < o.CrossCheck {
				sample = append(sample, sampled{rec, allowed})
			} else if j := rng.IntN(checked); j < o.CrossCheck {
				sample[j] = sampled{rec, allowed}
			}
		}

		tally(rep, g, rec, allowed, func() string { return cause(ctx, ev, req) }, ex)
	}
	rep.Groups = g.sorted()
	ctrlRep.Groups = cg.sorted()
	rep.Control.Found = ctrlRep.Differ

	if len(sample) > 0 {
		rep.CrossCheck = &CrossCheck{Revision: string(src.Token), Sampled: len(sample)}
		view := src.Server.Using(tupl.Exact(src.Token))
		var first *sampled
		for start := 0; start < len(sample); start += crossBatch {
			part := sample[start:min(start+crossBatch, len(sample))]
			reqs := make([]tupl.CheckRequest, len(part))
			for i, s := range part {
				reqs[i] = s.rec.Check
			}
			got, err := view.CheckAll(ctx, reqs...)
			if err != nil {
				return rep, fmt.Errorf("cross-checking on the server: %w", err)
			}
			for i, s := range part {
				if got[i] == s.allowed {
					rep.CrossCheck.Agreed++
				} else if first == nil {
					first = &part[i]
				}
			}
		}
		if first != nil {
			return rep, fmt.Errorf("%w: %d of %d sampled records differ; line %d, %s, is %v in the snapshot and %v on the server",
				ErrDisagree, rep.CrossCheck.Sampled-rep.CrossCheck.Agreed, rep.CrossCheck.Sampled,
				first.rec.Line, first.rec.Check, first.allowed, !first.allowed)
		}
	}

	denies, allows := count(ctrlRep, TuplDenies), count(ctrlRep, TuplAllows)
	switch {
	case rep.Control.Expected == 0:
		return rep, fmt.Errorf("%w: no record that tupl could check was allowed by the other system, so a working tupl and an empty one look the same", ErrControl)
	case ctrlRep.Differ != rep.Control.Expected || denies != rep.Control.Expected || allows != 0 || ctrlRep.Errors != 0:
		return rep, fmt.Errorf("%w: with every permission stripped, %d records differ (%d where tupl denies, %d where it allows, and %d errors), but %d were allowed by the other system, and exactly those must differ, all where tupl denies",
			ErrControl, ctrlRep.Differ, denies, allows, ctrlRep.Errors, rep.Control.Expected)
	}
	return rep, nil
}

// tally adds one checked record to a report: tupl's answer, allowed, against
// the record's. why words tupl's cause, and is called only for a
// difference.
func tally(rep *Report, g *groups, rec Record, allowed bool, why func() string, ex Example) {
	typ, perm := rec.Check.Resource.Type, rec.Check.Permission
	switch compareOutcome(allowed, nil, rec.Allowed) {
	case tupl.Agree:
		rep.Agree++
	case tupl.TuplAllows:
		rep.Differ++
		g.add(TuplAllows, typ, perm, why(), "", ex)
	case tupl.TuplDenies:
		rep.Differ++
		g.add(TuplDenies, typ, perm, why(), "", ex)
	}
}

func request(c tupl.CheckRequest) eval.Request {
	return eval.Request{Resource: c.Resource, Permission: c.Permission, Subject: c.Subject, Context: c.Context}
}

// cause words why ev decided req; a check that failed, as one refused as
// invalid on one side, is worded by its kind.
func cause(ctx context.Context, ev *eval.Evaluator, req eval.Request) string {
	_, c, _, err := ev.Cause(ctx, req)
	if err != nil {
		return errorKind(err)
	}
	return c
}

// errorKind names an error tupl gave instead of an answer.
func errorKind(err error) string {
	switch {
	case errors.Is(err, datastore.ErrInvalid):
		return "not_in_schema"
	case errors.Is(err, eval.ErrCycle):
		return "cycle"
	case errors.Is(err, eval.ErrMaxWork):
		return "max_work"
	case errors.Is(err, eval.ErrMaxDepth):
		return "max_depth"
	}
	return "error: " + err.Error()
}
