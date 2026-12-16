package eval

import (
	"context"
	"strings"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// The causes of a denial that name no relation.
const (
	CauseUnknownSubject  = "unknown_subject"
	CauseUnknownResource = "unknown_resource"
	CauseNoGrant         = "no_grant"
	// CauseConditional is a caveat the request's context leaves undecided:
	// the cause reads "conditional (missing: a, b)".
	CauseConditional = "conditional"
)

// Cause explains a request, and says in one line why it was decided, in a
// form that groups alike decisions together.
//
// An allowed request's cause is "via" and the relationships on the path that
// grants it, with their ids left out and a repeated step written once:
// "via document#parent@folder > folder#viewer@group#member > group#member@user".
// A denied request's cause is the first of these that fits:
//   - unknown_subject: no relationship names the subject;
//   - unknown_resource: no relationship is about the resource;
//   - "excluded document#banned": an exclusion took away what its base gave;
//   - "intersection document#approved": an intersection had the terms before
//     this one, but not this one;
//   - no_grant: no path reaches the subject.
func (e *Evaluator) Cause(ctx context.Context, req Request) (Result, string, *Explanation, error) {
	d, exp, err := e.ExplainDecision(ctx, req)
	if err != nil {
		return Denied, "", nil, err
	}
	res := d.Result
	if res == Conditional {
		// Not allowed, and not for want of a grant: for want of context.
		return res, CauseConditional + " (missing: " + strings.Join(d.Missing, ", ") + ")", exp, nil
	}
	if res == Allowed {
		path := proof(exp)
		if len(path) == 0 {
			// The explanation was cut before the path's end.
			return res, "via …", exp, nil
		}
		return res, "via " + strings.Join(path, " > "), exp, nil
	}
	rel := req.Subject.Relation
	for _, unknown := range []struct {
		f     datastore.Filter
		cause string
	}{
		{datastore.Filter{Subject: &datastore.SubjectFilter{Type: req.Subject.Type, ID: req.Subject.ID, Relation: &rel}}, CauseUnknownSubject},
		{datastore.Filter{ResourceType: req.Resource.Type, ResourceID: req.Resource.ID}, CauseUnknownResource},
	} {
		found := false
		for _, err := range e.reader.Query(ctx, unknown.f, datastore.Page{Limit: 1}) {
			if err != nil {
				return Denied, "", nil, err
			}
			found = true
		}
		if !found {
			return res, unknown.cause, exp, nil
		}
	}
	if c := blocked(exp); c != "" {
		return res, c, exp, nil
	}
	return res, CauseNoGrant, exp, nil
}

// proof lists the steps of an allowed explanation's granting path: one
// granting branch of each union, the base of each exclusion, and every term
// of an intersection, in parentheses.
func proof(e *Explanation) []string {
	var out []string
	step := func(s string) {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	var walk func(*Explanation)
	walk = func(e *Explanation) {
		switch e.Kind {
		case KindTuple, KindWildcard:
			step(edge(e.Tuple))
		case KindSelf:
			step("self " + e.Object.Type + "#" + e.Relation)
		case KindFixpoint:
			step(e.Object.Type + "#" + e.Relation + " (fixpoint)")
		case KindExclusion:
			if len(e.Children) > 0 && e.Children[0].Allowed {
				walk(e.Children[0])
			}
			return
		case KindIntersection:
			var terms []string
			for _, c := range e.Children {
				if c.Allowed {
					terms = append(terms, strings.Join(proof(c), " > "))
				}
			}
			step("(" + strings.Join(terms, " & ") + ")")
			return
		}
		for _, c := range e.Children {
			if c.Allowed {
				walk(c)
				return
			}
		}
	}
	walk(e)
	return out
}

// edge writes a relationship without its ids: document#parent@folder, or
// document#viewer@user:* for a wildcard.
func edge(rel string) string {
	r, err := tuple.Parse(rel)
	if err != nil {
		return "relationship"
	}
	s := r.Resource.Type + "#" + r.Relation + "@" + r.Subject.Type
	if r.Subject.ID == tuple.Wildcard {
		s += ":" + tuple.Wildcard
	}
	if r.Subject.Relation != "" {
		s += "#" + r.Subject.Relation
	}
	return s
}

// blocked finds, depth first, an exclusion that took away what its base
// gave, or an intersection that had some of its terms.
func blocked(e *Explanation) string {
	if e == nil || e.Allowed {
		return ""
	}
	switch n := len(e.Children); {
	case e.Kind == KindExclusion && n == 2 && e.Children[0].Allowed && e.Children[1].Allowed:
		return "excluded " + shape(e.Children[1])
	case e.Kind == KindIntersection && n > 1 && e.Children[0].Allowed && !e.Children[n-1].Allowed:
		return "intersection " + shape(e.Children[n-1])
	}
	for _, c := range e.Children {
		if s := blocked(c); s != "" {
			return s
		}
	}
	return ""
}

// shape names a node without ids: document#banned for a relation or
// permission, the expression's text for an operator.
func shape(e *Explanation) string {
	switch e.Kind {
	case KindPermission, KindRelation, KindFixpoint, KindCycle, KindSelf:
		return e.Object.Type + "#" + e.Relation
	}
	return e.Expr
}
