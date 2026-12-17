package eval

import (
	"context"
	"slices"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// reachWork is how many times MaxWork Reach may find.
const reachWork = 10

// member names a relation or permission of a type.
type member struct{ typ, name string }

// arrowUse is a permission perm of typ whose expression has left->right.
type arrowUse struct{ typ, left, perm string }

// uses says what each relation or permission feeds, for walking back from a
// subject, as far as the schema allows anything to:
//   - computed: the permissions of the same type that use it outside the
//     subtracted side of an exclusion;
//   - sets: whether some relation takes it as a subject set, as
//     group#member, so that relationships may name it;
//   - arrows: for an object of a type and a right-hand name, the
//     permissions with an arrow whose left relation takes that type.
type uses struct {
	computed map[member][]string
	sets     map[member]bool
	arrows   map[member][]arrowUse
}

func usesOf(s *schema.Schema) *uses {
	u := &uses{computed: map[member][]string{}, sets: map[member]bool{}, arrows: map[member][]arrowUse{}}
	for _, d := range s.File.Definitions {
		for _, m := range d.Members {
			if m.Kind == schema.Relation {
				for _, t := range m.Types {
					if t.Relation != "" {
						u.sets[member{t.Type, t.Relation}] = true
					}
				}
				continue
			}
			var walk func(schema.Expr)
			walk = func(e schema.Expr) {
				switch e := e.(type) {
				case *schema.Ref:
					k := member{d.Name, e.Name}
					if !slices.Contains(u.computed[k], m.Name) {
						u.computed[k] = append(u.computed[k], m.Name)
					}
				case *schema.Arrow:
					left := s.Member(d.Name, e.Left)
					if left == nil {
						return
					}
					// An arrow follows a subject's object, whatever its
					// relation, but never a wildcard.
					var seen []string
					for _, t := range left.Types {
						if t.Wildcard || slices.Contains(seen, t.Type) {
							continue
						}
						seen = append(seen, t.Type)
						k := member{t.Type, e.Right}
						u.arrows[k] = append(u.arrows[k], arrowUse{d.Name, e.Left, m.Name})
					}
				case *schema.Union:
					for _, x := range e.Items {
						walk(x)
					}
				case *schema.Intersect:
					for _, x := range e.Items {
						walk(x)
					}
				case *schema.Exclude:
					walk(e.Base)
				}
			}
			walk(m.Expr)
		}
	}
	return u
}

// Reach walks back from sub, and calls found with every object and relation
// or permission that sub may have: those whose relationships name sub or its
// type's wildcard, those that use what was found, the subject sets of what
// was found, and the objects whose arrows lead to what was found. Exclusions
// and intersections are not weighed, so what it finds is a superset of what
// sub has, and each still needs a check; what it doesn't find, sub doesn't
// have. It walks a level at a time, the level's reads in one QueryEach,
// which a store that batches answers in a round trip or a few. It stops with
// ErrMaxWork once it has found reachWork times MaxWork nodes: finding one
// costs a query, far less than a check.
func (e *Evaluator) Reach(ctx context.Context, sub tuple.Subject, found func(obj tuple.Object, rel string)) error {
	if e.uses == nil {
		e.uses = usesOf(e.schema)
	}
	u := e.uses
	seen := map[node]bool{}
	var next []node
	push := func(n node) {
		if !seen[n] {
			seen[n] = true
			next = append(next, n)
		}
	}
	// A level's reads: each filter, and what to do with each relationship
	// it finds.
	var fs []datastore.Filter
	var fns []func(tuple.Relationship)
	read := func(f datastore.Filter, fn func(tuple.Relationship)) {
		fs = append(fs, f)
		fns = append(fns, fn)
	}
	readAll := func() error {
		defer func() { fs, fns = nil, nil }()
		if len(fs) == 0 {
			return nil
		}
		got, err := e.reader.QueryEach(ctx, fs)
		if err != nil {
			return err
		}
		for i, rels := range got {
			for _, r := range rels {
				fns[i](r)
			}
		}
		return nil
	}
	direct := func(r tuple.Relationship) { push(node{r.Resource, r.Relation}) }
	// A subject set has the relation it names.
	if sub.Relation != "" {
		push(node{sub.Object(), sub.Relation})
	}
	rel := sub.Relation
	read(datastore.Filter{Subject: &datastore.SubjectFilter{Type: sub.Type, ID: sub.ID, Relation: &rel}}, direct)
	if sub.ID != tuple.Wildcard {
		read(datastore.Filter{Subject: &datastore.SubjectFilter{Type: sub.Type, ID: tuple.Wildcard}}, direct)
	}
	if err := readAll(); err != nil {
		return err
	}
	for len(next) > 0 {
		level := next
		next = nil
		for _, n := range level {
			if len(seen) > reachWork*e.opts.MaxWork {
				return ErrMaxWork
			}
			found(n.obj, n.rel)
			for _, p := range u.computed[member{n.obj.Type, n.rel}] {
				push(node{n.obj, p})
			}
			if u.sets[member{n.obj.Type, n.rel}] {
				r := n.rel
				read(datastore.Filter{Subject: &datastore.SubjectFilter{Type: n.obj.Type, ID: n.obj.ID, Relation: &r}}, direct)
			}
			for _, a := range u.arrows[member{n.obj.Type, n.rel}] {
				// An arrow follows a subject's object, whatever its relation.
				perm := a.perm
				read(datastore.Filter{ResourceType: a.typ, Relation: a.left, Subject: &datastore.SubjectFilter{Type: n.obj.Type, ID: n.obj.ID}},
					func(r tuple.Relationship) { push(node{r.Resource, perm}) })
			}
		}
		if err := readAll(); err != nil {
			return err
		}
	}
	return nil
}
