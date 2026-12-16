package tupl

import (
	"encoding/json"
	"fmt"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/tuple"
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
// tupl.Object("team", "eng").Rel("member") for team:eng#member.
func (s Subject) Rel(rel string) Subject {
	s.Relation = rel
	return s
}

func (s Subject) String() string { return tuple.Subject(s).String() }

// Can starts a check: tupl.User("alice").Can("edit").On("document", "readme").
func (s Subject) Can(permission string) Asking { return Asking{s, permission} }

// As starts a relationship: tupl.User("alice").As("editor").On("document", "readme").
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

// All completes a lookup of every resource of type typ the subject has the
// permission on: tupl.User("alice").Can("view").All("document").
func (a Asking) All(typ string) LookupRequest {
	return LookupRequest{ResourceType: typ, Permission: a.permission, Subject: tuple.Subject(a.subject)}
}

// LookupRequest asks for the resources of a type Subject has Permission on.
type LookupRequest struct {
	ResourceType string
	Permission   string
	Subject      tuple.Subject
	// Context gives caveats' parameters. A lookup returns only what is
	// definitely allowed: not what a caveat leaves conditional.
	Context map[string]any
}

// With sets the request's caveat context.
func (l LookupRequest) With(context map[string]any) LookupRequest {
	l.Context = context
	return l
}

// Subjects starts a lookup of the subjects of type typ that have a
// permission: tupl.Subjects("user").Can("view").On("document", "readme").
func Subjects(typ string) SubjectsOf { return SubjectsOf{typ} }

// SubjectsOf is a subject lookup without its permission.
type SubjectsOf struct{ typ string }

// Can adds the permission.
func (s SubjectsOf) Can(permission string) SubjectsAsking { return SubjectsAsking{s.typ, permission} }

// SubjectsAsking is a subject lookup without its resource.
type SubjectsAsking struct{ typ, permission string }

// On completes the lookup.
func (a SubjectsAsking) On(typ, id string) SubjectsRequest {
	return SubjectsRequest{Resource: tuple.Object{Type: typ, ID: id}, Permission: a.permission, SubjectType: a.typ}
}

// SubjectsRequest asks for the subjects of SubjectType that have Permission
// on Resource.
type SubjectsRequest struct {
	Resource    tuple.Object
	Permission  string
	SubjectType string
	// Context gives caveats' parameters, as in LookupRequest.
	Context map[string]any
}

// With sets the request's caveat context.
func (s SubjectsRequest) With(context map[string]any) SubjectsRequest {
	s.Context = context
	return s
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
	// Legacy is another system's decision for the same question, set with
	// ComparedWith. It doesn't change the answer.
	Legacy *bool
	// Context gives caveats' parameters, at most 4 KiB as JSON. Where a
	// relationship stores a value for the same parameter, the stored one
	// wins.
	Context map[string]any
}

// With sets the check's caveat context:
// tupl.User("alice").Can("view").On("document", "readme").With(map[string]any{"user_ip": ip}).
func (c CheckRequest) With(context map[string]any) CheckRequest {
	c.Context = context
	return c
}

func (c CheckRequest) String() string { return c.request().String() }

func (c CheckRequest) request() eval.Request {
	return eval.Request{Resource: c.Resource, Permission: c.Permission, Subject: c.Subject, Context: c.Context}
}

// Caveated returns caveat name with context stored with it, its context in
// canonical form, for a relationship's Caveat. context may be nil.
func Caveated(name string, context map[string]any) (tuple.Caveat, error) {
	c := tuple.Caveat{Name: name}
	if len(context) > 0 {
		b, err := json.Marshal(context)
		if err != nil {
			return tuple.Caveat{}, fmt.Errorf("caveat %s: its context: %w", name, err)
		}
		if c.Context, err = tuple.CanonicalContext(string(b)); err != nil {
			return tuple.Caveat{}, fmt.Errorf("caveat %s: %w", name, err)
		}
	}
	return c, c.Validate()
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

// WriteRequestOf returns the updates and conditions of ops, in order, as one
// datastore request. Clients use it to send a write.
func WriteRequestOf(ops ...WriteOp) datastore.WriteRequest {
	var req datastore.WriteRequest
	for _, op := range ops {
		req.Updates = append(req.Updates, op.updates...)
		if op.cond != nil {
			if op.post {
				req.Postconditions = append(req.Postconditions, *op.cond)
			} else {
				req.Preconditions = append(req.Preconditions, *op.cond)
			}
		}
	}
	return req
}
