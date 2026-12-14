package server

import (
	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore"
	"github.com/chandanpasunoori/zbar/eval"
	zbarv1 "github.com/chandanpasunoori/zbar/gen/zbar/v1"
	"github.com/chandanpasunoori/zbar/tuple"
)

func objectIn(o *zbarv1.ObjectRef) tuple.Object {
	return tuple.Object{Type: o.GetType(), ID: o.GetId()}
}

func objectOut(o tuple.Object) *zbarv1.ObjectRef {
	if o == (tuple.Object{}) {
		return nil
	}
	return &zbarv1.ObjectRef{Type: o.Type, Id: o.ID}
}

func subjectIn(s *zbarv1.SubjectRef) tuple.Subject {
	return tuple.Subject{Type: s.GetType(), ID: s.GetId(), Relation: s.GetRelation()}
}

func subjectOut(s tuple.Subject) *zbarv1.SubjectRef {
	return &zbarv1.SubjectRef{Type: s.Type, Id: s.ID, Relation: s.Relation}
}

func relIn(r *zbarv1.Relationship) tuple.Relationship {
	return tuple.Relationship{Resource: objectIn(r.GetResource()), Relation: r.GetRelation(), Subject: subjectIn(r.GetSubject())}
}

func relOut(r tuple.Relationship) *zbarv1.Relationship {
	return &zbarv1.Relationship{Resource: objectOut(r.Resource), Relation: r.Relation, Subject: subjectOut(r.Subject)}
}

func relsOut(rs []tuple.Relationship) []*zbarv1.Relationship {
	out := make([]*zbarv1.Relationship, len(rs))
	for i, r := range rs {
		out[i] = relOut(r)
	}
	return out
}

func filterIn(f *zbarv1.RelationshipFilter) datastore.Filter {
	out := datastore.Filter{All: f.GetAll(), ResourceType: f.GetResourceType(), ResourceID: f.GetResourceId(), Relation: f.GetRelation()}
	if s := f.GetSubject(); s != nil {
		out.Subject = &datastore.SubjectFilter{Type: s.GetType(), ID: s.GetId(), Relation: s.Relation, NonWildcard: s.GetNonWildcard()}
	}
	return out
}

func filterOut(f datastore.Filter) *zbarv1.RelationshipFilter {
	out := &zbarv1.RelationshipFilter{All: f.All, ResourceType: f.ResourceType, ResourceId: f.ResourceID, Relation: f.Relation}
	if s := f.Subject; s != nil {
		out.Subject = &zbarv1.SubjectFilter{Type: s.Type, Id: s.ID, Relation: s.Relation, NonWildcard: s.NonWildcard}
	}
	return out
}

func conditionsIn(cs []*zbarv1.Condition, post bool) ([]zbar.WriteOp, error) {
	var out []zbar.WriteOp
	for i, c := range cs {
		f := filterIn(c.GetFilter())
		switch c.GetMust() {
		case zbarv1.Condition_MUST_MATCH:
			if post {
				out = append(out, zbar.Ensure(f))
			} else {
				out = append(out, zbar.Require(f))
			}
		case zbarv1.Condition_MUST_NOT_MATCH:
			if post {
				out = append(out, zbar.EnsureNone(f))
			} else {
				out = append(out, zbar.Forbid(f))
			}
		default:
			return nil, datastore.Invalid("condition %d: set must to MUST_MATCH or MUST_NOT_MATCH", i)
		}
	}
	return out, nil
}

func preconditionsIn(cs []*zbarv1.Condition) ([]datastore.Precondition, error) {
	var out []datastore.Precondition
	for i, c := range cs {
		p := datastore.Precondition{Filter: filterIn(c.GetFilter())}
		switch c.GetMust() {
		case zbarv1.Condition_MUST_MATCH:
			p.Must = datastore.Match
		case zbarv1.Condition_MUST_NOT_MATCH:
			p.Must = datastore.NoMatch
		default:
			return nil, datastore.Invalid("condition %d: set must to MUST_MATCH or MUST_NOT_MATCH", i)
		}
		out = append(out, p)
	}
	return out, nil
}

func resultOut(allowed bool) zbarv1.Result {
	if allowed {
		return zbarv1.Result_RESULT_HAS_PERMISSION
	}
	return zbarv1.Result_RESULT_NO_PERMISSION
}

func explanationOut(e *eval.Explanation) *zbarv1.Explanation {
	if e == nil {
		return nil
	}
	out := &zbarv1.Explanation{
		Kind: string(e.Kind), Allowed: e.Allowed, Object: objectOut(e.Object), Relation: e.Relation,
		Expr: e.Expr, Relationship: e.Tuple, Note: e.Note, More: int32(e.More),
	}
	for _, c := range e.Children {
		out.Children = append(out.Children, explanationOut(c))
	}
	return out
}

func treeOut(t *eval.Tree) *zbarv1.PermissionTree {
	out := &zbarv1.PermissionTree{Kind: string(t.Kind), Object: objectOut(t.Object), Relation: t.Relation, Expr: t.Expr}
	for _, s := range t.Subjects {
		out.Subjects = append(out.Subjects, subjectOut(s))
	}
	for _, c := range t.Children {
		out.Children = append(out.Children, treeOut(c))
	}
	return out
}

func orphansOut(os []zbar.Orphans) []*zbarv1.Orphans {
	var out []*zbarv1.Orphans
	for _, o := range os {
		out = append(out, &zbarv1.Orphans{Reason: o.Reason, Filter: filterOut(o.Filter), Count: int32(o.Count), Sample: relsOut(o.Sample)})
	}
	return out
}
