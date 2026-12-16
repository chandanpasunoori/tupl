package client

import (
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/eval"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/internal/caveatpb"
	"github.com/chandanpasunoori/tupl/tuple"
)

func consistencyPB(c tupl.Consistency) *tuplv1.Consistency {
	switch c.Mode() {
	case tupl.ModeAtLeast:
		return &tuplv1.Consistency{Requirement: &tuplv1.Consistency_AtLeastAsFresh{AtLeastAsFresh: string(c.Token())}}
	case tupl.ModeExact:
		return &tuplv1.Consistency{Requirement: &tuplv1.Consistency_AtExactSnapshot{AtExactSnapshot: string(c.Token())}}
	case tupl.ModeFull:
		return &tuplv1.Consistency{Requirement: &tuplv1.Consistency_FullyConsistent{FullyConsistent: true}}
	}
	return &tuplv1.Consistency{Requirement: &tuplv1.Consistency_MinimizeLatency{MinimizeLatency: true}}
}

func objectPB(o tuple.Object) *tuplv1.ObjectRef { return &tuplv1.ObjectRef{Type: o.Type, Id: o.ID} }

func objectIn(o *tuplv1.ObjectRef) tuple.Object {
	return tuple.Object{Type: o.GetType(), ID: o.GetId()}
}

func subjectPB(s tuple.Subject) *tuplv1.SubjectRef {
	return &tuplv1.SubjectRef{Type: s.Type, Id: s.ID, Relation: s.Relation}
}

func subjectIn(s *tuplv1.SubjectRef) tuple.Subject {
	return tuple.Subject{Type: s.GetType(), ID: s.GetId(), Relation: s.GetRelation()}
}

func relationshipPB(r tuple.Relationship) *tuplv1.Relationship {
	out := &tuplv1.Relationship{Resource: objectPB(r.Resource), Relation: r.Relation, Subject: subjectPB(r.Subject)}
	if r.Expiration != 0 {
		out.ExpiresAt = timestamppb.New(r.Expiration.Time())
	}
	out.Caveat = caveatpb.Out(r.Caveat)
	return out
}

func relationshipIn(r *tuplv1.Relationship) tuple.Relationship {
	out := tuple.Relationship{Resource: objectIn(r.GetResource()), Relation: r.GetRelation(), Subject: subjectIn(r.GetSubject())}
	if ts := r.GetExpiresAt(); ts != nil {
		out.Expiration = tuple.ExpiresAt(ts.AsTime())
	}
	out.Caveat = caveatpb.In(r.GetCaveat())
	return out
}

func filterPB(f datastore.Filter) *tuplv1.RelationshipFilter {
	out := &tuplv1.RelationshipFilter{All: f.All, ResourceType: f.ResourceType, ResourceId: f.ResourceID, Relation: f.Relation}
	if s := f.Subject; s != nil {
		out.Subject = &tuplv1.SubjectFilter{Type: s.Type, Id: s.ID, Relation: s.Relation, NonWildcard: s.NonWildcard}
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

func conditionsPB(cs []datastore.Precondition) []*tuplv1.Condition {
	var out []*tuplv1.Condition
	for _, c := range cs {
		must := tuplv1.Condition_MUST_MATCH
		if c.Must == datastore.NoMatch {
			must = tuplv1.Condition_MUST_NOT_MATCH
		}
		out = append(out, &tuplv1.Condition{Filter: filterPB(c.Filter), Must: must})
	}
	return out
}

func explanationIn(e *tuplv1.Explanation) *tupl.Explanation {
	if e == nil {
		return nil
	}
	out := &eval.Explanation{
		Kind: eval.Kind(e.GetKind()), Allowed: e.GetAllowed(), Object: objectIn(e.GetObject()), Relation: e.GetRelation(),
		Expr: e.GetExpr(), Tuple: e.GetRelationship(), Note: e.GetNote(), More: int(e.GetMore()), Conditional: e.GetConditional(),
	}
	for _, c := range e.GetChildren() {
		out.Children = append(out.Children, explanationIn(c))
	}
	return out
}

func treeIn(t *tuplv1.PermissionTree) *tupl.Tree {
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
