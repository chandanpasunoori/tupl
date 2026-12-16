package migrate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Unseen is the id Compare gives the subject it adds for each subject type,
// one that no relationship names, so that access granted to everyone, as
// by a wildcard, shows up. If the id is taken, dashes are added until it
// isn't.
const Unseen = "tupl-unseen"

// strip makes the control's side. Tests replace it with one that strips
// nothing, which the control must catch.
var strip = (*Source).stripped

// CompareOptions control Compare.
type CompareOptions struct {
	// Permissions limits the comparison to these type#permission pairs.
	// Default: every pair both sides have.
	Permissions []string
	// Examples is how many examples each group keeps. Default 3.
	Examples int
	// Progress, if set, gets a line about every two seconds.
	Progress io.Writer
	// Workers is how many subjects are compared at once. Default
	// GOMAXPROCS. The report is the same whatever it is.
	Workers int
	// Now is the moment both sides are judged at, for expirations.
	// Default: when the comparison starts.
	Now time.Time
	// allowEmpty accepts an A that allows nothing, for an import's plan:
	// a store before its first backfill does. The control must still
	// find exactly what A allows.
	allowEmpty bool
}

// access is one permission on one object.
type access struct {
	obj  tuple.Object
	perm string
}

// side is what one source allows one subject.
type side struct {
	src     *Source
	ev      *eval.Evaluator
	allowed map[access]bool
	failed  map[access]string
}

// Compare enumerates the access two sources give and reports where they
// differ, grouped by cause, in both directions. The subjects are the
// terminal ones, without a relation, that either side names, plus for each
// subject type one that no relationship names (see Unseen); a subject set
// such as group:eng#member is not enumerated itself, but what it grants
// its members is. For each subject, every resource and permission it may
// have on either side is checked on both.
//
// The control runs with it: A against B with every permission stripped,
// which must differ by exactly what A allows, and A must allow something.
// It fails with ErrControl otherwise, and the report proves nothing.
func Compare(ctx context.Context, a, b *Source, o CompareOptions) (*Report, error) {
	if o.Examples == 0 {
		o.Examples = 3
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	ctx = tupl.WithNow(ctx, o.Now)
	rep := &Report{Kind: "compare", A: a.Name, B: b.Name, Now: o.Now.UTC()}
	scope := map[pair]bool{}
	inB := map[pair]bool{}
	for _, p := range b.permissions() {
		inB[p] = true
	}
	inA := map[pair]bool{}
	for _, p := range a.permissions() {
		inA[p] = true
		if inB[p] {
			scope[p] = true
		} else {
			rep.OnlyInA = append(rep.OnlyInA, p.String())
		}
	}
	for _, p := range b.permissions() {
		if !inA[p] {
			rep.OnlyInB = append(rep.OnlyInB, p.String())
		}
	}
	if len(o.Permissions) > 0 {
		want := map[pair]bool{}
		for _, s := range o.Permissions {
			typ, perm, ok := strings.Cut(s, "#")
			if !ok || !scope[pair{typ, perm}] {
				return nil, fmt.Errorf("%s: not a type#permission both sides have", s)
			}
			want[pair{typ, perm}] = true
		}
		scope = want
	}
	if len(scope) == 0 {
		return nil, errors.New("the two sides have no type#permission in common to compare")
	}

	subs := subjectsOf(a, b)
	rep.Subjects = len(subs)
	ctrl, err := strip(b, ctx)
	if err != nil {
		return nil, err
	}
	g := newGroups(o.Examples)
	// The control is tallied through exactly the code that builds the
	// report, into a report of its own, so that a fault in counting or
	// grouping differences fails the control too.
	ctrlRep, cg := &Report{}, newGroups(0)
	ctrlErrors := 0
	start, shown := time.Now(), time.Now()
	// Subjects are independent: workers compare a window of them at a
	// time, and their outcomes are merged in subject order, so the report
	// doesn't depend on which finished first.
	workers := o.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	window := 64 * workers
	for lo := 0; lo < len(subs); lo += window {
		if o.Progress != nil && time.Since(shown) >= 2*time.Second {
			shown = time.Now()
			fmt.Fprintf(o.Progress, "compare: %d of %d subjects, %s\n", lo, len(subs), time.Since(start).Round(time.Second))
		}
		part := subs[lo:min(lo+window, len(subs))]
		outs := make([][2]*outcome, len(part))
		next := make(chan int)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range next {
					outs[i] = compareSubject(ctx, a, b, ctrl, part[i], scope, o.Examples)
				}
			})
		}
		for i := range part {
			next <- i
		}
		close(next)
		wg.Wait()
		for _, out := range outs {
			real, control := out[0], out[1]
			if real.err != nil {
				return nil, real.err
			}
			merge(rep, g, real)
			merge(ctrlRep, cg, control)
			ctrlErrors += control.errorsB
		}
	}
	rep.Groups = g.sorted()
	ctrlRep.Groups = cg.sorted()
	rep.Control.Expected = rep.AllowedA
	rep.Control.Found = ctrlRep.Differ
	onlyA, onlyB := count(ctrlRep, OnlyA), count(ctrlRep, OnlyB)
	switch {
	case rep.Control.Expected == 0 && !o.allowEmpty:
		return rep, fmt.Errorf("%w: A allows nothing in what is compared, so a working comparison and a broken one look the same", ErrControl)
	case ctrlRep.Differ != rep.Control.Expected || onlyA != rep.Control.Expected || onlyB != 0 || ctrlErrors != 0:
		return rep, fmt.Errorf("%w: against B with every permission stripped, %d accesses differ (%d that only A allows, %d that only B does, and %d errors), but A allows %d, and exactly those must differ, all of them only in A",
			ErrControl, ctrlRep.Differ, onlyA, onlyB, ctrlErrors, rep.Control.Expected)
	}
	return rep, nil
}

// outcome is one subject's comparison of two sides: its counts, and its
// differences and failures grouped as a report groups them, in the order
// they were found.
type outcome struct {
	allowedA, allowedB, total, agree, differ, errorsA, errorsB int
	groups                                                     []*Group
	err                                                        error
}

// compareSubject compares what a and b allow sub, and what a and the
// control do. Both go through collect. It words the real differences while
// the sides' evaluators are at hand, and keeps no evaluator, whose memo
// can be large.
func compareSubject(ctx context.Context, a, b, ctrl *Source, sub tuple.Subject, scope map[pair]bool, examples int) [2]*outcome {
	fail := func(err error) [2]*outcome { return [2]*outcome{{err: err}, {err: err}} }
	sa, err := a.side(ctx, sub, scope)
	if err != nil {
		return fail(err)
	}
	sb, err := b.side(ctx, sub, scope)
	if err != nil {
		return fail(err)
	}
	sc, err := ctrl.side(ctx, sub, scope)
	if err != nil {
		return fail(err)
	}
	return [2]*outcome{collect(ctx, sa, sb, sub, true, examples), collect(ctx, sa, sc, sub, false, 0)}
}

// collect compares what sides x and y allow sub: every access either
// allows, and every check that failed. Causes are worded only when
// explain is set; the control needs none, as they count nothing.
func collect(ctx context.Context, x, y *side, sub tuple.Subject, explain bool, examples int) *outcome {
	out := &outcome{allowedA: len(x.allowed), allowedB: len(y.allowed)}
	g := newGroups(examples)
	why := func(s *side, req eval.Request, allowed bool) string {
		if !explain {
			return ""
		}
		return s.why(ctx, req, allowed)
	}
	for _, f := range []*side{x, y} {
		name, n := "A", &out.errorsA
		if f == y {
			name, n = "B", &out.errorsB
		}
		for _, k := range sortedKeys(f.failed) {
			*n++
			g.add(Failed, k.obj.Type, k.perm, name+": "+f.failed[k], "", Example{Subject: sub.String(), Resource: k.obj.String()})
		}
	}
	for _, k := range sortedKeys(union(x.allowed, y.allowed)) {
		out.total++
		ex := Example{Subject: sub.String(), Resource: k.obj.String()}
		req := eval.Request{Resource: k.obj, Permission: k.perm, Subject: sub}
		switch {
		case x.allowed[k] && y.allowed[k]:
			out.agree++
		case x.allowed[k]:
			out.differ++
			g.add(OnlyA, k.obj.Type, k.perm, why(x, req, true), why(y, req, false), ex)
		default:
			out.differ++
			g.add(OnlyB, k.obj.Type, k.perm, why(y, req, true), why(x, req, false), ex)
		}
	}
	out.groups = g.inOrder()
	return out
}

// merge adds one subject's outcome to a report and its groups.
func merge(rep *Report, g *groups, out *outcome) {
	rep.AllowedA += out.allowedA
	rep.AllowedB += out.allowedB
	rep.Total += out.total
	rep.Agree += out.agree
	rep.Differ += out.differ
	rep.Errors += out.errorsA + out.errorsB
	for _, sg := range out.groups {
		g.merge(sg)
	}
}

// subjectsOf returns the subjects to enumerate, sorted.
func subjectsOf(srcs ...*Source) []tuple.Subject {
	set := map[tuple.Subject]bool{}
	types := map[string]bool{}
	for _, s := range srcs {
		s.subjects(func(sub tuple.Subject) {
			set[sub] = true
			types[sub.Type] = true
		}, func(typ string) { types[typ] = true })
	}
	for typ := range types {
		id := Unseen
		for set[tuple.Subject{Type: typ, ID: id}] {
			id += "-"
		}
		set[tuple.Subject{Type: typ, ID: id}] = true
	}
	out := make([]tuple.Subject, 0, len(set))
	for sub := range set {
		out = append(out, sub)
	}
	slices.SortFunc(out, func(x, y tuple.Subject) int { return cmp.Compare(x.String(), y.String()) })
	return out
}

// side finds what s allows sub, within scope. A snapshot checks every
// candidate its walk back from sub finds, and a check that fails counts as
// a failure. None is refused as invalid: the type and permission are in
// scope on both sides, the subject is never a wildcard, and a subject whose
// type the schema lacks is named by none of the relationships, which fit
// the schema, so the walk finds nothing to check.
func (s *Source) side(ctx context.Context, sub tuple.Subject, scope map[pair]bool) (*side, error) {
	out := &side{src: s, allowed: map[access]bool{}, failed: map[access]string{}}
	if s.listing != nil {
		for k := range s.listing[sub] {
			res, perm, _ := strings.Cut(k, "#")
			obj, err := tuple.ParseObject(res)
			if err != nil {
				return nil, err
			}
			if scope[pair{obj.Type, perm}] {
				out.allowed[access{obj, perm}] = true
			}
		}
		return out, nil
	}
	ev, err := s.evaluator(ctx)
	if err != nil {
		return nil, err
	}
	out.ev = ev
	var cands []access
	err = ev.Reach(ctx, sub, func(obj tuple.Object, rel string) {
		if scope[pair{obj.Type, rel}] {
			cands = append(cands, access{obj, rel})
		}
	})
	if err != nil {
		return nil, fmt.Errorf("%s: walking back from %s: %w", s.Name, sub, err)
	}
	for _, c := range cands {
		res, err := ev.Check(ctx, eval.Request{Resource: c.obj, Permission: c.perm, Subject: sub})
		switch {
		case err == nil:
			if res == eval.Allowed {
				out.allowed[c] = true
			}
		case ctx.Err() != nil:
			return nil, ctx.Err()
		default:
			out.failed[c] = errorKind(err)
		}
	}
	return out, nil
}

// why words a side's decision: its cause for a snapshot, or whether a
// listing lists it.
func (s *side) why(ctx context.Context, req eval.Request, allowed bool) string {
	if s.ev == nil {
		if allowed {
			return "listed"
		}
		return "not listed"
	}
	return cause(ctx, s.ev, req)
}

func union(x, y map[access]bool) map[access]bool {
	out := make(map[access]bool, len(x)+len(y))
	for k := range x {
		out[k] = true
	}
	for k := range y {
		out[k] = true
	}
	return out
}

func sortedKeys[V any](m map[access]V) []access {
	out := make([]access, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.SortFunc(out, func(x, y access) int {
		return cmp.Or(cmp.Compare(x.obj.Type, y.obj.Type), cmp.Compare(x.perm, y.perm), cmp.Compare(x.obj.ID, y.obj.ID))
	})
	return out
}
