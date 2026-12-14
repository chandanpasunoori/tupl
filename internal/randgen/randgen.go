// Package randgen makes random schemas and relationships for property tests.
// It leans toward exclusions, arrows back to the same type and subject sets
// that loop, which are where evaluators go wrong.
package randgen

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/chandanpasunoori/zbar/schema"
	"github.com/chandanpasunoori/zbar/tuple"
)

// Case is a random schema with relationships.
type Case struct {
	Text   string
	Schema *schema.Schema
	// Rels are allowed by the schema; Stray are not and should grant nothing.
	Rels  []tuple.Relationship
	Stray []tuple.Relationship
	// IDs lists the object ids used for each type.
	IDs map[string][]string
}

type typeSpec struct {
	name    string
	rels    []string
	perms   []string
	members []string
}

// New returns a random case.
func New(r *rand.Rand) *Case {
	for {
		text, types := genSchema(r)
		s, err := schema.Load(text)
		if err != nil {
			continue
		}
		c := &Case{Text: text, Schema: s, IDs: map[string][]string{}}
		c.IDs["user"] = []string{"u1", "u2", "e@example.org", "u:4"}
		for _, t := range types {
			n := 2 + r.IntN(2)
			c.IDs[t.name] = []string{"a", "b", "c", "d"}[:n]
		}
		c.genRels(r)
		c.genStray(r)
		return c
	}
}

func pick[T any](r *rand.Rand, xs []T) T { return xs[r.IntN(len(xs))] }

func genSchema(r *rand.Rand) (string, []*typeSpec) {
	n := 2 + r.IntN(3)
	types := make([]*typeSpec, n)
	for i := range types {
		t := &typeSpec{name: fmt.Sprintf("t%d", i)}
		for j := range 1 + r.IntN(3) {
			t.rels = append(t.rels, fmt.Sprintf("r%d", j))
		}
		if r.IntN(2) == 0 {
			t.rels = append(t.rels, "parent")
		}
		for j := range 1 + r.IntN(3) {
			t.perms = append(t.perms, fmt.Sprintf("p%d", j))
		}
		t.members = append(slices.Clone(t.rels), t.perms...)
		types[i] = t
	}
	var b strings.Builder
	b.WriteString("definition user {}\n")
	allowed := map[string][]string{}
	for _, t := range types {
		fmt.Fprintf(&b, "definition %s {\n", t.name)
		for _, rel := range t.rels {
			refs := genTypes(r, t, rel, types)
			allowed[t.name+"#"+rel] = refs
			fmt.Fprintf(&b, "\trelation %s: %s\n", rel, strings.Join(refs, " | "))
		}
		for i, p := range t.perms {
			refsOK := append(slices.Clone(t.rels), t.perms[:i]...)
			e := genExpr(r, 2+r.IntN(2), t, refsOK, allowed, types)
			fmt.Fprintf(&b, "\tpermission %s = %s\n", p, e)
		}
		b.WriteString("}\n")
	}
	return b.String(), types
}

func genTypes(r *rand.Rand, t *typeSpec, rel string, types []*typeSpec) []string {
	if rel == "parent" {
		refs := []string{t.name}
		if r.IntN(3) == 0 {
			refs = append(refs, pick(r, types).name)
		}
		return dedupe(refs)
	}
	var refs []string
	for range 1 + r.IntN(3) {
		switch k := r.IntN(10); {
		case k < 3:
			refs = append(refs, "user")
		case k < 4:
			if r.IntN(2) == 0 {
				refs = append(refs, "user:*")
			} else {
				refs = append(refs, pick(r, types).name+":*")
			}
		case k < 6:
			refs = append(refs, pick(r, types).name)
		case k < 8:
			// A loop: this type's own relation.
			refs = append(refs, t.name+"#"+rel)
		default:
			o := pick(r, types)
			refs = append(refs, o.name+"#"+pick(r, o.members))
		}
	}
	return dedupe(refs)
}

func dedupe(xs []string) []string {
	var out []string
	for _, x := range xs {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func genExpr(r *rand.Rand, depth int, t *typeSpec, refs []string, allowed map[string][]string, types []*typeSpec) string {
	if depth == 0 || r.IntN(4) == 0 {
		switch k := r.IntN(10); {
		case k < 1:
			return "nil"
		case k < 5:
			if a := genArrow(r, t, allowed, types); a != "" {
				return a
			}
		}
		return pick(r, refs)
	}
	ops := []string{" + ", " & ", " - ", " - "}
	op := pick(r, ops)
	n := 2
	if op != " - " && r.IntN(3) == 0 {
		n = 3
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "(" + genExpr(r, depth-1, t, refs, allowed, types) + ")"
	}
	return strings.Join(parts, op)
}

func genArrow(r *rand.Rand, t *typeSpec, allowed map[string][]string, types []*typeSpec) string {
	left := pick(r, t.rels)
	if slices.Contains(t.rels, "parent") && r.IntN(2) == 0 {
		left = "parent"
	}
	var targets []*typeSpec
	for _, ref := range allowed[t.name+"#"+left] {
		if strings.Contains(ref, ":*") {
			return ""
		}
		name, _, _ := strings.Cut(ref, "#")
		for _, o := range types {
			if o.name == name {
				targets = append(targets, o)
			}
		}
	}
	if len(targets) == 0 {
		return ""
	}
	return left + "->" + pick(r, pick(r, targets).members)
}

func (c *Case) object(r *rand.Rand, typ string) string { return pick(r, c.IDs[typ]) }

func (c *Case) genRels(r *rand.Rand) {
	seen := map[string]bool{}
	for _, d := range c.Schema.File.Definitions {
		for _, id := range c.IDs[d.Name] {
			for _, m := range d.Members {
				if m.Kind != schema.Relation {
					continue
				}
				for range r.IntN(3) {
					t := pick(r, m.Types)
					sub := tuple.Subject{Type: t.Type, Relation: t.Relation}
					if t.Wildcard {
						sub.ID = tuple.Wildcard
					} else {
						sub.ID = c.object(r, t.Type)
					}
					rel := tuple.Relationship{Resource: tuple.Object{Type: d.Name, ID: id}, Relation: m.Name, Subject: sub}
					if !seen[rel.String()] {
						seen[rel.String()] = true
						c.Rels = append(c.Rels, rel)
					}
				}
			}
		}
	}
}

// genStray makes relationships the schema doesn't allow: a wildcard where
// none is listed, a subject type that isn't listed, a subject relation that
// isn't listed, and a relation the type doesn't have.
func (c *Case) genStray(r *rand.Rand) {
	seen := map[string]bool{}
	for _, rel := range c.Rels {
		seen[rel.String()] = true
	}
	defs := c.Schema.File.Definitions[1:]
	for range r.IntN(5) {
		d := pick(r, defs)
		res := tuple.Object{Type: d.Name, ID: c.object(r, d.Name)}
		var rels []*schema.Member
		for _, m := range d.Members {
			if m.Kind == schema.Relation {
				rels = append(rels, m)
			}
		}
		m := pick(r, rels)
		var sub tuple.Subject
		relName := m.Name
		switch r.IntN(4) {
		case 0:
			typ := pick(r, c.Schema.File.Definitions).Name
			sub = tuple.Subject{Type: typ, ID: tuple.Wildcard}
		case 1:
			typ := pick(r, c.Schema.File.Definitions).Name
			sub = tuple.Subject{Type: typ, ID: c.object(r, typ)}
		case 2:
			o := pick(r, defs)
			rel := "zz"
			if len(o.Members) > 0 && r.IntN(2) == 0 {
				rel = pick(r, o.Members).Name
			}
			sub = tuple.Subject{Type: o.Name, ID: c.object(r, o.Name), Relation: rel}
		case 3:
			relName = "zz"
			sub = tuple.Subject{Type: "user", ID: c.object(r, "user")}
		}
		rel := tuple.Relationship{Resource: res, Relation: relName, Subject: sub}
		if mem := c.Schema.Member(d.Name, relName); mem != nil && mem.Allows(sub) || seen[rel.String()] {
			continue
		}
		seen[rel.String()] = true
		c.Stray = append(c.Stray, rel)
	}
}

// Subjects returns the subjects worth checking: every user and object, an
// unknown user, and a sample of subject sets.
func (c *Case) Subjects(r *rand.Rand, sets int) []tuple.Subject {
	var out []tuple.Subject
	var all []tuple.Subject
	for _, d := range c.Schema.File.Definitions {
		for _, id := range c.IDs[d.Name] {
			out = append(out, tuple.Subject{Type: d.Name, ID: id})
			for _, m := range d.Members {
				all = append(all, tuple.Subject{Type: d.Name, ID: id, Relation: m.Name})
			}
		}
	}
	out = append(out, tuple.Subject{Type: "user", ID: "nobody"})
	r.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	return append(out, all[:min(sets, len(all))]...)
}

// Objects returns every object of every type with relations.
func (c *Case) Objects() []tuple.Object {
	var out []tuple.Object
	for _, d := range c.Schema.File.Definitions {
		if len(d.Members) == 0 {
			continue
		}
		for _, id := range c.IDs[d.Name] {
			out = append(out, tuple.Object{Type: d.Name, ID: id})
		}
	}
	return out
}
