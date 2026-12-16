package server

import (
	"encoding/json"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/eval"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/internal/caveatpb"
	"github.com/chandanpasunoori/tupl/tuple"
)

func objectIn(o *tuplv1.ObjectRef) tuple.Object {
	return tuple.Object{Type: o.GetType(), ID: o.GetId()}
}

func objectOut(o tuple.Object) *tuplv1.ObjectRef {
	if o == (tuple.Object{}) {
		return nil
	}
	return &tuplv1.ObjectRef{Type: o.Type, Id: o.ID}
}

func subjectIn(s *tuplv1.SubjectRef) tuple.Subject {
	return tuple.Subject{Type: s.GetType(), ID: s.GetId(), Relation: s.GetRelation()}
}

func subjectOut(s tuple.Subject) *tuplv1.SubjectRef {
	return &tuplv1.SubjectRef{Type: s.Type, Id: s.ID, Relation: s.Relation}
}

// relIn converts a relationship from the API, caveat and all.
func relIn(r *tuplv1.Relationship) tuple.Relationship {
	out := tuple.Relationship{Resource: objectIn(r.GetResource()), Relation: r.GetRelation(), Subject: subjectIn(r.GetSubject())}
	if ts := r.GetExpiresAt(); ts != nil {
		out.Expiration = tuple.ExpiresAt(ts.AsTime())
	}
	out.Caveat = caveatpb.In(r.GetCaveat())
	return out
}

// contextIn converts a request's caveat context: nil when it sets nothing,
// and refused over tuple.MaxContextBytes as JSON.
func contextIn(s *structpb.Struct) (map[string]any, error) {
	if len(s.GetFields()) == 0 {
		return nil, nil
	}
	m := s.AsMap()
	b, err := json.Marshal(m)
	if err != nil {
		return nil, datastore.Invalid("context: %v", err)
	}
	if len(b) > tuple.MaxContextBytes {
		return nil, datastore.Invalid("context has %d bytes as JSON; the limit is %d", len(b), tuple.MaxContextBytes)
	}
	return m, nil
}

// decisionOut is a Decision's result in the API.
func decisionOut(d eval.Decision) tuplv1.Result {
	if d.Result == eval.Conditional {
		return tuplv1.Result_RESULT_CONDITIONAL
	}
	return resultOut(d.Result == eval.Allowed)
}

// expiresAtIn checks a written relationship's expires_at: one that relIn
// would turn into "never", or change, is refused.
func expiresAtIn(r *tuplv1.Relationship) error {
	ts := r.GetExpiresAt()
	switch {
	case ts == nil:
		return nil
	case !ts.IsValid() || ts.GetSeconds() < 0 || (ts.GetSeconds() == 0 && ts.GetNanos() < 1000):
		return datastore.Invalid("expires_at %v is out of range: it must be after 1970 and before the year 10000", ts.AsTime())
	case ts.GetNanos()%1000 != 0:
		return datastore.Invalid("expires_at %v has nanoseconds: it is kept to the microsecond", ts.AsTime())
	}
	return nil
}

func relOut(r tuple.Relationship) *tuplv1.Relationship {
	out := &tuplv1.Relationship{Resource: objectOut(r.Resource), Relation: r.Relation, Subject: subjectOut(r.Subject)}
	if r.Expiration != 0 {
		out.ExpiresAt = timestamppb.New(r.Expiration.Time())
	}
	out.Caveat = caveatpb.Out(r.Caveat)
	return out
}

func relsOut(rs []tuple.Relationship) []*tuplv1.Relationship {
	out := make([]*tuplv1.Relationship, len(rs))
	for i, r := range rs {
		out[i] = relOut(r)
	}
	return out
}

func filterIn(f *tuplv1.RelationshipFilter) datastore.Filter {
	out := datastore.Filter{All: f.GetAll(), ResourceType: f.GetResourceType(), ResourceID: f.GetResourceId(), Relation: f.GetRelation()}
	if s := f.GetSubject(); s != nil {
		out.Subject = &datastore.SubjectFilter{Type: s.GetType(), ID: s.GetId(), Relation: s.Relation, NonWildcard: s.GetNonWildcard()}
	}
	return out
}

func filterOut(f datastore.Filter) *tuplv1.RelationshipFilter {
	out := &tuplv1.RelationshipFilter{All: f.All, ResourceType: f.ResourceType, ResourceId: f.ResourceID, Relation: f.Relation}
	if s := f.Subject; s != nil {
		out.Subject = &tuplv1.SubjectFilter{Type: s.Type, Id: s.ID, Relation: s.Relation, NonWildcard: s.NonWildcard}
	}
	return out
}

func conditionsIn(cs []*tuplv1.Condition, post bool) ([]tupl.WriteOp, error) {
	var out []tupl.WriteOp
	for i, c := range cs {
		f := filterIn(c.GetFilter())
		switch c.GetMust() {
		case tuplv1.Condition_MUST_MATCH:
			if post {
				out = append(out, tupl.Ensure(f))
			} else {
				out = append(out, tupl.Require(f))
			}
		case tuplv1.Condition_MUST_NOT_MATCH:
			if post {
				out = append(out, tupl.EnsureNone(f))
			} else {
				out = append(out, tupl.Forbid(f))
			}
		default:
			return nil, datastore.Invalid("condition %d: set must to MUST_MATCH or MUST_NOT_MATCH", i)
		}
	}
	return out, nil
}

func preconditionsIn(cs []*tuplv1.Condition) ([]datastore.Precondition, error) {
	var out []datastore.Precondition
	for i, c := range cs {
		p := datastore.Precondition{Filter: filterIn(c.GetFilter())}
		switch c.GetMust() {
		case tuplv1.Condition_MUST_MATCH:
			p.Must = datastore.Match
		case tuplv1.Condition_MUST_NOT_MATCH:
			p.Must = datastore.NoMatch
		default:
			return nil, datastore.Invalid("condition %d: set must to MUST_MATCH or MUST_NOT_MATCH", i)
		}
		out = append(out, p)
	}
	return out, nil
}

func resultOut(allowed bool) tuplv1.Result {
	if allowed {
		return tuplv1.Result_RESULT_HAS_PERMISSION
	}
	return tuplv1.Result_RESULT_NO_PERMISSION
}

func explanationOut(e *eval.Explanation) *tuplv1.Explanation {
	if e == nil {
		return nil
	}
	out := &tuplv1.Explanation{
		Kind: string(e.Kind), Allowed: e.Allowed, Object: objectOut(e.Object), Relation: e.Relation,
		Expr: e.Expr, Relationship: e.Tuple, Note: e.Note, More: int32(e.More), Conditional: e.Conditional,
	}
	for _, c := range e.Children {
		out.Children = append(out.Children, explanationOut(c))
	}
	return out
}

func treeOut(t *eval.Tree) *tuplv1.PermissionTree {
	out := &tuplv1.PermissionTree{Kind: string(t.Kind), Object: objectOut(t.Object), Relation: t.Relation, Expr: t.Expr}
	for _, s := range t.Subjects {
		out.Subjects = append(out.Subjects, subjectOut(s))
	}
	for _, c := range t.Children {
		out.Children = append(out.Children, treeOut(c))
	}
	return out
}

func orphansOut(os []tupl.Orphans) []*tuplv1.Orphans {
	var out []*tuplv1.Orphans
	for _, o := range os {
		g := &tuplv1.Orphans{Reason: o.Reason, Count: int32(o.Count), Sample: relsOut(o.Sample)}
		if !o.Broad {
			g.Filter = filterOut(o.Filter)
		}
		out = append(out, g)
	}
	return out
}
