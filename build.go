package zbar

import (
	"example.com/zbar/datastore"
	"example.com/zbar/eval"
	"example.com/zbar/tuple"
)

// Relationship says that a subject has a relation on a resource.
type Relationship = tuple.Relationship

// Filter selects relationships; see datastore.Filter.
type Filter = datastore.Filter

// Subject is who a check or a grant is about: an object such as user:alice,
// every object of a type (user:*), or the holders of a relation on an object
// (team:eng#member).
type Subject tuple.Subject

// User returns the subject user:id.
func User(id string) Subject { return Subject{Type: "user", ID: id} }

// Object returns the subject typ:id.
func Object(typ, id string) Subject { return Subject{Type: typ, ID: id} }

// Everyone returns typ:*, every subject of a type. It can be granted where the
// schema lists typ:*, and can't be checked.
func Everyone(typ string) Subject { return Subject{Type: typ, ID: tuple.Wildcard} }

// Rel returns the subject set of the holders of rel on s, such as
// zbar.Object("team", "eng").Rel("member") for team:eng#member.
func (s Subject) Rel(rel string) Subject {
	s.Relation = rel
	return s
}

func (s Subject) String() string { return tuple.Subject(s).String() }

// Can starts a check: zbar.User("alice").Can("edit").On("document", "readme").
func (s Subject) Can(permission string) Asking { return Asking{s, permission} }

// As starts a relationship: zbar.User("alice").As("editor").On("document", "readme").
func (s Subject) As(relation string) Granting { return Granting{s, relation} }

// Asking is a check without its resource.
type Asking struct {
	subject    Subject
	permission string
}

// On completes the check.
func (a Asking) On(typ, id string) CheckRequest {
	return CheckRequest{Resource: tuple.Object{Type: typ, ID: id}, Permission: a.permission, Subject: tuple.Subject(a.subject)}
}

// Granting is a relationship without its resource.
type Granting struct {
	subject  Subject
	relation string
}

// On completes the relationship.
func (g Granting) On(typ, id string) Relationship {
	return Relationship{Resource: tuple.Object{Type: typ, ID: id}, Relation: g.relation, Subject: tuple.Subject(g.subject)}
}

// CheckRequest asks whether Subject has Permission on Resource.
type CheckRequest struct {
	Resource   tuple.Object
	Permission string
	Subject    tuple.Subject
}

func (c CheckRequest) String() string { return c.request().String() }

func (c CheckRequest) request() eval.Request {
	return eval.Request{Resource: c.Resource, Permission: c.Permission, Subject: c.Subject}
}

// Match returns a filter on a resource type, id and relation; empty strings
// match anything.
func Match(typ, id, relation string) Filter {
	return Filter{ResourceType: typ, ResourceID: id, Relation: relation}
}

// WriteOp is one part of an atomic write: an update or a condition.
type WriteOp struct {
	updates []datastore.Update
	cond    *datastore.Precondition
	post    bool
}

func updates(op datastore.Op, rels []Relationship) WriteOp {
	w := WriteOp{}
	for _, r := range rels {
		w.updates = append(w.updates, datastore.Update{Op: op, Rel: r})
	}
	return w
}

// Touch writes relationships, leaving existing ones in place.
func Touch(rels ...Relationship) WriteOp { return updates(datastore.Touch, rels) }

// Create writes relationships and fails if any exists.
func Create(rels ...Relationship) WriteOp { return updates(datastore.Create, rels) }

// Delete removes relationships; missing ones are ignored.
func Delete(rels ...Relationship) WriteOp { return updates(datastore.Delete, rels) }

// Require makes the write fail unless f matches before it.
func Require(f Filter) WriteOp { return cond(f, datastore.Match, false) }

// Forbid makes the write fail if f matches before it.
func Forbid(f Filter) WriteOp { return cond(f, datastore.NoMatch, false) }

// Ensure makes the write fail unless f matches after it, as in "the account
// still has an owner".
func Ensure(f Filter) WriteOp { return cond(f, datastore.Match, true) }

// EnsureNone makes the write fail if f matches after it.
func EnsureNone(f Filter) WriteOp { return cond(f, datastore.NoMatch, true) }

func cond(f Filter, must datastore.Must, post bool) WriteOp {
	return WriteOp{cond: &datastore.Precondition{Filter: f, Must: must}, post: post}
}
