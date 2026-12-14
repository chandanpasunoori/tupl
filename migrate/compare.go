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

	"example.com/zbar/datastore"
	"example.com/zbar/eval"
	"example.com/zbar/tuple"
)

// Unseen is the id Compare gives the subject it adds for each subject type,
// one that no relationship names, so that access granted to everyone, as
// by a wildcard, shows up. If the id is taken, dashes are added until it
// isn't.
const Unseen = "zbar-unseen"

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
	rep := &Report{Kind: "compare", A: a.Name, B: b.Name}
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
		outs := make([]*outcome, len(part))
		next := make(chan int)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range next {
					outs[i] = compareSubject(ctx, a, b, ctrl, part[i], scope)
				}
			})
		}
		for i := range part {
			next <- i
		}
		close(next)
		wg.Wait()
		for _, out := range outs {
			if out.err != nil {
				return nil, out.err
			}
			rep.AllowedA += out.allowedA
			rep.AllowedB += out.allowedB
			rep.Control.Expected += out.allowedA
			rep.Control.Found += out.ctrlFound
			rep.Total += out.total
			rep.Agree += out.agree
			rep.Errors += out.errors
			for _, d := range out.items {
				if d.direction != Failed {
					rep.Differ++
				}
				g.add(d.direction, d.typ, d.perm, d.cause, d.denial, d.ex)
			}
		}
	}
	rep.Groups = g.sorted()
	switch {
	case rep.Control.Expected == 0:
		return rep, fmt.Errorf("%w: A allows nothing in what is compared, so a working comparison and a broken one look the same", ErrControl)
	case rep.Control.Found != rep.Control.Expected:
		return rep, fmt.Errorf("%w: against B with every permission stripped, %d accesses differ, but A allows %d, and exactly those must differ",
			ErrControl, rep.Control.Found, rep.Control.Expected)
	}
	return rep, nil
}

// outcome is how the two sides and the control compare for one subject.
type outcome struct {
	allowedA, allowedB, ctrlFound, total, agree, errors int
	// items are the subject's differences and failures, in order.
	items []item
	err   error
}

type item struct {
	direction, typ, perm, cause, denial string
	ex                                  Example
}

// compareSubject compares what a, b and the control allow sub. It words
// each difference while the sides' evaluators are at hand, and keeps no
// evaluator, whose memo can be large.
func compareSubject(ctx context.Context, a, b, ctrl *Source, sub tuple.Subject, scope map[pair]bool) *outcome {
	out := &outcome{}
	sa, err := a.side(ctx, sub, scope)
	if err != nil {
		return &outcome{err: err}
	}
	sb, err := b.side(ctx, sub, scope)
	if err != nil {
		return &outcome{err: err}
	}
	sc, err := ctrl.side(ctx, sub, scope)
	if err != nil {
		return &outcome{err: err}
	}
	out.allowedA, out.allowedB = len(sa.allowed), len(sb.allowed)
	out.ctrlFound = diff(sa.allowed, sc.allowed) + diff(sc.allowed, sa.allowed)
	for _, f := range []*side{sa, sb} {
		name := "A"
		if f == sb {
			name = "B"
		}
		for _, k := range sortedKeys(f.failed) {
			out.errors++
			out.items = append(out.items, item{Failed, k.obj.Type, k.perm, name + ": " + f.failed[k], "", Example{Subject: sub.String(), Resource: k.obj.String()}})
		}
	}
	for _, k := range sortedKeys(union(sa.allowed, sb.allowed)) {
		out.total++
		ex := Example{Subject: sub.String(), Resource: k.obj.String()}
		req := eval.Request{Resource: k.obj, Permission: k.perm, Subject: sub}
		switch {
		case sa.allowed[k] && sb.allowed[k]:
			out.agree++
		case sa.allowed[k]:
			out.items = append(out.items, item{OnlyA, k.obj.Type, k.perm, sa.why(ctx, req, true), sb.why(ctx, req, false), ex})
		default:
			out.items = append(out.items, item{OnlyB, k.obj.Type, k.perm, sb.why(ctx, req, true), sa.why(ctx, req, false), ex})
		}
	}
	return out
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
// candidate its walk back from sub finds; a check refused as invalid, for
// a subject the permission can never have, is a denial.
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
		case errors.Is(err, datastore.ErrInvalid):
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

func diff(x, y map[access]bool) int {
	n := 0
	for k := range x {
		if !y[k] {
			n++
		}
	}
	return n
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
