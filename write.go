package tupl

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/schema"
)

// Grant writes relationships, leaving existing ones in place.
func (z *Engine) Grant(ctx context.Context, rels ...Relationship) (Token, error) {
	return z.Write(ctx, Touch(rels...))
}

// Revoke deletes relationships; missing ones are ignored.
func (z *Engine) Revoke(ctx context.Context, rels ...Relationship) (Token, error) {
	return z.Write(ctx, Delete(rels...))
}

// Write applies updates and conditions atomically: all of them or none.
// Written relationships must be allowed by the schema, and conditions may
// name only its types and relations. It returns the write's token.
func (z *Engine) Write(ctx context.Context, ops ...WriteOp) (Token, error) {
	rev, err := z.write(ctx, WriteRequestOf(ops...))
	if err != nil {
		return "", err
	}
	return z.token(ctx, rev)
}

func (z *Engine) write(ctx context.Context, req datastore.WriteRequest) (Revision, error) {
	if req.Now.IsZero() {
		req.Now = NowOf(ctx)
	}
	needsSchema := len(req.Preconditions)+len(req.Postconditions) > 0
	for _, u := range req.Updates {
		needsSchema = needsSchema || u.Op != datastore.Delete
	}
	if !needsSchema {
		return z.ds.Write(ctx, req)
	}
	// The write carries the schema revision it was validated against. If the
	// schema changes first, validate again and retry once.
	for attempt := 0; ; attempt++ {
		snap, err := z.Head(ctx)
		if err != nil {
			return 0, err
		}
		for _, u := range req.Updates {
			if u.Op == datastore.Delete {
				continue
			}
			if err := ValidateRelationship(snap.Schema(), u.Rel); err != nil {
				return 0, err
			}
		}
		for i, c := range slices.Concat(req.Preconditions, req.Postconditions) {
			if err := ValidateFilter(snap.Schema(), c.Filter); err != nil {
				return 0, fmt.Errorf("condition %d: %w", i, err)
			}
		}
		req.IfSchema = snap.SchemaRevision()
		rev, err := z.ds.Write(ctx, req)
		if errors.Is(err, datastore.ErrSchemaChanged) && attempt == 0 {
			continue
		}
		return rev, err
	}
}

// ValidateRelationship checks that the schema allows r: its type and relation
// exist, the relation is not a permission, and it lists the subject's type,
// wildcard or subject set.
func ValidateRelationship(s *schema.Schema, r Relationship) error {
	if err := r.Validate(); err != nil {
		return datastore.Invalid("%s: %v", r, err)
	}
	if s.Definition(r.Resource.Type) == nil {
		return datastore.Invalid("%s: unknown type %q", r, r.Resource.Type)
	}
	m := s.Member(r.Resource.Type, r.Relation)
	if m == nil {
		return datastore.Invalid("%s: %q has no relation %q", r, r.Resource.Type, r.Relation)
	}
	if m.Kind == schema.Permission {
		return datastore.Invalid("%s: %s#%s is a permission; only relations can be written", r, r.Resource.Type, r.Relation)
	}
	if m.Allows(r.Subject) && !m.AllowsRelationship(r.Subject, r.Expiration != 0, r.Caveat.Name) {
		form := (&schema.TypeRef{Type: r.Subject.Type, Relation: r.Subject.Relation, Wildcard: r.Subject.IsWildcard(),
			Expiration: r.Expiration != 0, Caveat: r.Caveat.Name}).String()
		return datastore.Invalid("%s: relation %s#%s doesn't allow %s (it allows %s)", r.Full(), r.Resource.Type, r.Relation, form, allowedTypes(m))
	}
	if r.Caveat.Name != "" {
		_, prog := s.Caveat(r.Caveat.Name)
		if prog == nil {
			return datastore.Invalid("%s: the schema has no caveat %q", r.Full(), r.Caveat.Name)
		}
		context, err := r.Caveat.ContextMap()
		if err != nil {
			return datastore.Invalid("%s: %v", r.Full(), err)
		}
		if err := prog.CheckContext(context); err != nil {
			return datastore.Invalid("%s: %v", r.Full(), err)
		}
	}
	if !m.Allows(r.Subject) {
		what := "subject type " + r.Subject.Type
		switch {
		case r.Subject.IsWildcard():
			what = "the wildcard " + r.Subject.Type + ":*"
		case r.Subject.Relation != "":
			what = "the subject set " + r.Subject.Type + "#" + r.Subject.Relation
		}
		return datastore.Invalid("%s: relation %s#%s doesn't allow %s (it allows %s)", r, r.Resource.Type, r.Relation, what, allowedTypes(m))
	}
	return nil
}

// ValidateFilter checks that a filter names only types and relations the
// schema has, so a misspelled condition fails instead of never matching.
// Permissions are refused: filters match stored relationships.
func ValidateFilter(s *schema.Schema, f Filter) error {
	if err := f.Validate(); err != nil {
		return err
	}
	if f.All {
		return nil
	}
	if f.ResourceType != "" && s.Definition(f.ResourceType) == nil {
		return datastore.Invalid("filter %v: unknown type %q", f, f.ResourceType)
	}
	if f.Relation != "" {
		types := []string{f.ResourceType}
		if f.ResourceType == "" {
			types = nil
			for _, d := range s.File.Definitions {
				types = append(types, d.Name)
			}
		}
		found := false
		for _, t := range types {
			m := s.Member(t, f.Relation)
			if m != nil && m.Kind == schema.Permission && f.ResourceType != "" {
				return datastore.Invalid("filter %v: %s#%s is a permission, and filters match stored relationships", f, t, f.Relation)
			}
			found = found || m != nil && m.Kind == schema.Relation
		}
		if !found {
			if f.ResourceType != "" {
				return datastore.Invalid("filter %v: %q has no relation %q", f, f.ResourceType, f.Relation)
			}
			return datastore.Invalid("filter %v: no type has a relation %q", f, f.Relation)
		}
	}
	if sub := f.Subject; sub != nil {
		if s.Definition(sub.Type) == nil {
			return datastore.Invalid("filter %v: unknown subject type %q", f, sub.Type)
		}
		if sub.Relation != nil && *sub.Relation != "" && s.Member(sub.Type, *sub.Relation) == nil {
			return datastore.Invalid("filter %v: subject type %q has no relation or permission %q", f, sub.Type, *sub.Relation)
		}
	}
	return nil
}

func allowedTypes(m *schema.Member) string {
	names := make([]string, len(m.Types))
	for i, t := range m.Types {
		names[i] = t.String()
	}
	return strings.Join(names, " | ")
}

// DeleteMatching deletes the relationships that match a filter; see
// datastore.DeleteRequest. The filter isn't checked against the schema, so
// relationships stranded by a forced schema change can still be removed.
func (z *Engine) DeleteMatching(ctx context.Context, req datastore.DeleteRequest) (datastore.DeleteResult, error) {
	if req.Now.IsZero() {
		req.Now = NowOf(ctx)
	}
	return z.ds.Delete(ctx, req)
}

// Read yields the relationships that match f, in key order, leaving out
// those that have expired. Like DeleteMatching, it doesn't check f against
// the schema.
func (z *Engine) Read(ctx context.Context, f Filter) iter.Seq2[Relationship, error] {
	return func(yield func(Relationship, error) bool) {
		rev, err := z.revision(ctx)
		if err != nil {
			yield(Relationship{}, err)
			return
		}
		for r, err := range datastore.Live(z.ds.At(rev), NowOf(ctx)).Query(ctx, f, datastore.Page{}) {
			if !yield(r, err) || err != nil {
				return
			}
		}
	}
}
