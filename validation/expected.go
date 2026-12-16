package validation

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Expected is one entry of the validation section: a resource#permission and
// the subjects expected to have it.
type Expected struct {
	Key      Item
	Subjects []Item
}

// The entry grammar follows SpiceDB's (pkg/validationfile/blocks):
// "[subject] is <object#relation>/<object#relation>", where the subject may
// end in [...] (caveated) and a wildcard may carry " - {excluded, ...}".
var (
	entryRe   = regexp.MustCompile(`^\s*\[(.*)]\s*(.*?)\s*$`)
	subjectRe = regexp.MustCompile(`^([^]\s]+)(\[\.\.\.])?(\s+-\s+\{([^}]+)})?$`)
	onrRe     = regexp.MustCompile(`<([^>]+)>`)
)

// caveated marks a subject that has the permission only under a caveat the
// validation's checks, which give no context, leave undecided.
const caveated = "[...]"

// expectation is a parsed entry, or a computed one.
type expectation struct {
	subject  string // canonical, with [...] when caveated and " - {...}" for wildcard exclusions
	via      []string
	line     int
	original string
}

func parseEntry(it Item) (expectation, error) {
	m := entryRe.FindStringSubmatch(it.Text)
	if m == nil {
		return expectation{}, fmt.Errorf("expected \"[subject] is <object#relation>\", got %q", it.Text)
	}
	sm := subjectRe.FindStringSubmatch(m[1])
	if sm == nil {
		return expectation{}, fmt.Errorf("can't read the subject %q", m[1])
	}
	sub, err := tuple.ParseSubject(sm[1])
	if err != nil {
		return expectation{}, err
	}
	e := expectation{subject: sub.String() + sm[2], line: it.Line, original: it.Text}
	if sm[4] != "" {
		if !sub.IsWildcard() {
			return expectation{}, fmt.Errorf("only a wildcard subject can have exclusions: %q", m[1])
		}
		var ex []string
		for p := range strings.SplitSeq(sm[4], ",") {
			x, err := tuple.ParseSubject(strings.TrimSpace(p))
			if err != nil {
				return expectation{}, err
			}
			ex = append(ex, x.String())
		}
		e.subject = withExclusions(sub.String()+sm[2], ex)
	}
	rest, ok := strings.CutPrefix(m[2], "is")
	if !ok {
		return expectation{}, fmt.Errorf("expected \"is <object#relation>\" after the subject, got %q", m[2])
	}
	for _, g := range onrRe.FindAllStringSubmatch(rest, -1) {
		obj, rel, ok := strings.Cut(g[1], "#")
		o, err := tuple.ParseObject(obj)
		if !ok || err != nil || tuple.ValidateRelation(rel) != nil {
			return expectation{}, fmt.Errorf("can't read <%s>: want <type:id#relation>", g[1])
		}
		e.via = append(e.via, o.String()+"#"+rel)
	}
	if len(e.via) == 0 {
		return expectation{}, fmt.Errorf("no <object#relation> after \"is\"")
	}
	slices.Sort(e.via)
	e.via = slices.Compact(e.via)
	return e, nil
}

func withExclusions(subject string, excluded []string) string {
	if len(excluded) == 0 {
		return subject
	}
	slices.Sort(excluded)
	return subject + " - {" + strings.Join(excluded, ", ") + "}"
}

// computeExpected lists who has a permission and through which stored
// relations. It walks the expansion of res#perm, expanding the subject sets it
// meets, and keeps each subject found that a check allows, with the relations
// that named it, or that a check leaves conditional, marked [...]. A wildcard
// is kept when it grants the permission, with the known subjects that still
// lack it, or have it only conditionally, listed as exclusions.
func computeExpected(ctx context.Context, snap *tupl.Snapshot, res tuple.Object, perm string) (map[string]*expectation, error) {
	ev := snap.EvaluatorAt(tupl.NowOf(ctx))
	via := map[string]map[string]bool{}
	subjects := map[string]tuple.Subject{}
	seen := map[string]bool{}
	var expand func(o tuple.Object, rel string) error
	expand = func(o tuple.Object, rel string) error {
		key := o.String() + "#" + rel
		if seen[key] || snap.Schema().Member(o.Type, rel) == nil {
			return nil
		}
		seen[key] = true
		t, err := ev.Expand(ctx, o, rel)
		if err != nil {
			return err
		}
		for _, leaf := range leaves(t) {
			onr := leaf.Object.String() + "#" + leaf.Relation
			for _, s := range leaf.Subjects {
				k := s.String()
				if via[k] == nil {
					via[k] = map[string]bool{}
				}
				via[k][onr] = true
				subjects[k] = s
				if s.Relation != "" {
					if err := expand(s.Object(), s.Relation); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := expand(res, perm); err != nil {
		return nil, err
	}
	out := map[string]*expectation{}
	for _, k := range slices.Sorted(maps.Keys(subjects)) {
		s := subjects[k]
		vias := slices.Sorted(maps.Keys(via[k]))
		if s.IsWildcard() {
			everyone, err := ev.EveryoneElseDecision(ctx, res, perm, s.Type)
			if err != nil {
				return nil, err
			}
			mark := ""
			switch everyone.Result {
			case eval.Denied:
				continue
			case eval.Conditional:
				mark = caveated
			}
			excluded, err := deniedKnown(ctx, ev, res, perm, s.Type, everyone.Result)
			if err != nil {
				return nil, err
			}
			name := withExclusions(k+mark, excluded)
			out[name] = &expectation{subject: name, via: vias}
			continue
		}
		r, err := ev.Check(ctx, eval.Request{Resource: res, Permission: perm, Subject: s})
		if err != nil {
			return nil, err
		}
		switch r {
		case eval.Allowed:
			out[k] = &expectation{subject: k, via: vias}
		case eval.Conditional:
			out[k+caveated] = &expectation{subject: k + caveated, via: vias}
		}
	}
	return out, nil
}

// leaves returns the relation nodes of a tree.
func leaves(t *eval.Tree) []*eval.Tree {
	var out []*eval.Tree
	if t.Kind == eval.KindRelation {
		out = append(out, t)
	}
	for _, c := range t.Children {
		out = append(out, leaves(c)...)
	}
	return out
}

// deniedKnown returns the subjects of type typ the store mentions that have
// less than everyone, whose answer is everyone: under an allowed wildcard,
// those not allowed; under a conditional one, those denied.
func deniedKnown(ctx context.Context, ev *eval.Evaluator, res tuple.Object, perm, typ string, everyone eval.Result) ([]string, error) {
	known, err := ev.KnownSubjects(ctx, typ)
	if err != nil {
		return nil, err
	}
	var denied []string
	for _, id := range known {
		r, err := ev.Check(ctx, eval.Request{Resource: res, Permission: perm, Subject: tuple.Subject{Type: typ, ID: id}})
		if err != nil {
			return nil, err
		}
		if r == eval.Denied || everyone == eval.Allowed && r != eval.Allowed {
			denied = append(denied, typ+":"+id)
		}
	}
	return denied, nil
}
