package client

import (
	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore"
	"github.com/chandanpasunoori/zbar/eval"
	zbarv1 "github.com/chandanpasunoori/zbar/gen/zbar/v1"
	"github.com/chandanpasunoori/zbar/tuple"
)

func consistencyPB(c zbar.Consistency) *zbarv1.Consistency {
	switch c.Mode() {
	case zbar.ModeAtLeast:
		return &zbarv1.Consistency{Requirement: &zbarv1.Consistency_AtLeastAsFresh{AtLeastAsFresh: string(c.Token())}}
	case zbar.ModeExact:
		return &zbarv1.Consistency{Requirement: &zbarv1.Consistency_AtExactSnapshot{AtExactSnapshot: string(c.Token())}}
	case zbar.ModeFull:
		return &zbarv1.Consistency{Requirement: &zbarv1.Consistency_FullyConsistent{FullyConsistent: true}}
	}
	return &zbarv1.Consistency{Requirement: &zbarv1.Consistency_MinimizeLatency{MinimizeLatency: true}}
}

func objectPB(o tuple.Object) *zbarv1.ObjectRef { return &zbarv1.ObjectRef{Type: o.Type, Id: o.ID} }

func objectIn(o *zbarv1.ObjectRef) tuple.Object {
	return tuple.Object{Type: o.GetType(), ID: o.GetId()}
}

func subjectPB(s tuple.Subject) *zbarv1.SubjectRef {
	return &zbarv1.SubjectRef{Type: s.Type, Id: s.ID, Relation: s.Relation}
}

func subjectIn(s *zbarv1.SubjectRef) tuple.Subject {
	return tuple.Subject{Type: s.GetType(), ID: s.GetId(), Relation: s.GetRelation()}
}

func relationshipPB(r tuple.Relationship) *zbarv1.Relationship {
	return &zbarv1.Relationship{Resource: objectPB(r.Resource), Relation: r.Relation, Subject: subjectPB(r.Subject)}
}

func relationshipIn(r *zbarv1.Relationship) tuple.Relationship {
	return tuple.Relationship{Resource: objectIn(r.GetResource()), Relation: r.GetRelation(), Subject: subjectIn(r.GetSubject())}
}

func filterPB(f datastore.Filter) *zbarv1.RelationshipFilter {
	out := &zbarv1.RelationshipFilter{All: f.All, ResourceType: f.ResourceType, ResourceId: f.ResourceID, Relation: f.Relation}
	if s := f.Subject; s != nil {
		out.Subject = &zbarv1.SubjectFilter{Type: s.Type, Id: s.ID, Relation: s.Relation, NonWildcard: s.NonWildcard}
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

func conditionsPB(cs []datastore.Precondition) []*zbarv1.Condition {
	var out []*zbarv1.Condition
	for _, c := range cs {
		must := zbarv1.Condition_MUST_MATCH
		if c.Must == datastore.NoMatch {
			must = zbarv1.Condition_MUST_NOT_MATCH
		}
		out = append(out, &zbarv1.Condition{Filter: filterPB(c.Filter), Must: must})
	}
	return out
}

func explanationIn(e *zbarv1.Explanation) *zbar.Explanation {
	if e == nil {
		return nil
	}
	out := &eval.Explanation{
		Kind: eval.Kind(e.GetKind()), Allowed: e.GetAllowed(), Object: objectIn(e.GetObject()), Relation: e.GetRelation(),
		Expr: e.GetExpr(), Tuple: e.GetRelationship(), Note: e.GetNote(), More: int(e.GetMore()),
	}
	for _, c := range e.GetChildren() {
		out.Children = append(out.Children, explanationIn(c))
	}
	return out
}

func treeIn(t *zbarv1.PermissionTree) *zbar.Tree {
	if t == nil {
		return nil
	}
	out := &eval.Tree{Kind: eval.Kind(t.GetKind()), Object: objectIn(t.GetObject()), Relation: t.GetRelation(), Expr: t.GetExpr()}
	for _, s := range t.GetSubjects() {
		out.Subjects = append(out.Subjects, subjectIn(s))
	}
	for _, c := range t.GetChildren() {
		out.Children = append(out.Children, treeIn(c))
	}
	return out
}
