package tupl

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/schema"
)

// SchemaResult reports a schema write.
type SchemaResult struct {
	// Revision is the new schema's revision, or 0 for a dry run, and Token
	// its token, or "".
	Revision Revision
	Token    Token
	Warnings []string
	// Orphans groups the stored relationships the new schema no longer
	// allows. A write without Force fails when there are any; with Force
	// they stay stored and grant nothing.
	Orphans []Orphans
}

// Orphans is one kind of relationship a schema change strands.
type Orphans struct {
	Reason string
	Filter Filter
	Count  int
	Sample []Relationship // the first few, in key order
}

const orphanSample = 5

// SchemaOption changes how a schema is written.
type SchemaOption func(*SchemaOptions)

// SchemaOptions is what the options of a schema write ask for.
type SchemaOptions struct{ Force, DryRun bool }

// Force writes a schema even if it orphans stored relationships.
func Force() SchemaOption { return func(o *SchemaOptions) { o.Force = true } }

// DryRun reports what a schema write would do, orphans included, without
// writing it.
func DryRun() SchemaOption { return func(o *SchemaOptions) { o.DryRun = true } }

// SchemaOptionsOf applies opts.
func SchemaOptionsOf(opts ...SchemaOption) SchemaOptions {
	var o SchemaOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// ErrOrphans is returned when a schema change would strand stored
// relationships. The error is an *OrphanError.
var ErrOrphans = errors.New("the schema change would orphan stored relationships")

// OrphanError lists what a refused schema change would orphan.
type OrphanError struct {
	Orphans []Orphans
}

func (e *OrphanError) Error() string {
	parts := make([]string, len(e.Orphans))
	for i, o := range e.Orphans {
		keys := make([]string, len(o.Sample))
		for j, r := range o.Sample {
			keys[j] = r.String()
		}
		more := ""
		if o.Count > len(o.Sample) {
			more = fmt.Sprintf(", and %d more", o.Count-len(o.Sample))
		}
		parts[i] = fmt.Sprintf("%s: %s%s", o.Reason, strings.Join(keys, ", "), more)
	}
	return fmt.Sprintf("%v (%s); write it with Force to keep them stored, granting nothing", ErrOrphans, strings.Join(parts, "; "))
}

func (e *OrphanError) Unwrap() error { return ErrOrphans }

// WriteSchema type-checks text and stores it as the new schema. It refuses a
// change that would orphan stored relationships unless Force is given.
func (z *Engine) WriteSchema(ctx context.Context, text string, opts ...SchemaOption) (*SchemaResult, error) {
	o := SchemaOptionsOf(opts...)
	next, err := schema.Load(text)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", datastore.ErrInvalid, err)
	}
	res := &SchemaResult{}
	for _, w := range next.Warnings {
		res.Warnings = append(res.Warnings, w.Error())
	}
	for attempt := 0; ; attempt++ {
		head, err := z.ds.Head(ctx)
		if err != nil {
			return nil, err
		}
		r := z.ds.At(head)
		stored, err := r.Schema(ctx)
		if err != nil {
			return nil, err
		}
		var prev *schema.Schema
		if stored.Revision != 0 {
			if prev, err = schema.Load(stored.Text); err != nil {
				return nil, fmt.Errorf("stored schema of revision %d doesn't load: %w", stored.Revision, err)
			}
		}
		checks := OrphanChecks(prev, next)
		if o.DryRun || o.Force {
			if res.Orphans, err = findOrphans(ctx, r, checks); err != nil {
				return nil, err
			}
			if o.DryRun {
				return res, nil
			}
		}
		w := datastore.SchemaWrite{Text: text, IfSchema: stored.Revision}
		if !o.Force {
			for _, c := range checks {
				w.Preconditions = append(w.Preconditions, datastore.Precondition{Filter: c.Filter, Must: datastore.NoMatch})
			}
		}
		rev, err := z.ds.WriteSchema(ctx, w)
		switch {
		case errors.Is(err, datastore.ErrSchemaChanged) && attempt == 0:
			continue
		case errors.Is(err, datastore.ErrPrecondition):
			head, herr := z.ds.Head(ctx)
			if herr != nil {
				return nil, herr
			}
			found, ferr := findOrphans(ctx, z.ds.At(head), checks)
			if ferr != nil {
				return nil, ferr
			}
			return nil, &OrphanError{Orphans: found}
		case err != nil:
			return nil, err
		}
		res.Revision = rev
		if res.Token, err = z.token(ctx, rev); err != nil {
			return nil, err
		}
		return res, nil
	}
}

// OrphanCheck is a filter for one kind of relationship a schema change
// strands.
type OrphanCheck struct {
	Filter Filter
	Reason string
}

// OrphanChecks returns the filters for every kind of stored relationship the
// change from prev to next would strand: a removed type, as resource or
// subject; a removed relation, or one that became a permission; a removed
// member still used as a subject set; and an allowed subject type, wildcard
// or subject set that a relation no longer lists.
func OrphanChecks(prev, next *schema.Schema) []OrphanCheck {
	if prev == nil {
		return nil
	}
	var out []OrphanCheck
	add := func(f Filter, format string, args ...any) {
		out = append(out, OrphanCheck{Filter: f, Reason: fmt.Sprintf(format, args...)})
	}
	for _, d := range prev.File.Definitions {
		if next.Definition(d.Name) == nil {
			add(Filter{ResourceType: d.Name}, "type %q removed", d.Name)
			add(Filter{Subject: &datastore.SubjectFilter{Type: d.Name}}, "type %q removed but used as a subject", d.Name)
			continue
		}
		for _, m := range d.Members {
			nm := next.Member(d.Name, m.Name)
			if nm == nil {
				add(Filter{Subject: &datastore.SubjectFilter{Type: d.Name, Relation: new(m.Name)}}, "%s#%s removed but used as a subject set", d.Name, m.Name)
			}
			if m.Kind != schema.Relation {
				continue
			}
			switch {
			case nm == nil:
				add(Filter{ResourceType: d.Name, Relation: m.Name}, "relation %s#%s removed", d.Name, m.Name)
				continue
			case nm.Kind != schema.Relation:
				add(Filter{ResourceType: d.Name, Relation: m.Name}, "relation %s#%s is now a permission", d.Name, m.Name)
				continue
			}
			for _, t := range m.Types {
				if listed(nm, t) {
					continue
				}
				sf := &datastore.SubjectFilter{Type: t.Type}
				switch {
				case t.Wildcard:
					sf.ID = "*"
				case t.Relation != "":
					sf.Relation = new(t.Relation)
				default:
					sf.Relation, sf.NonWildcard = new(""), true
				}
				add(Filter{ResourceType: d.Name, Relation: m.Name, Subject: sf}, "%s#%s no longer allows %s", d.Name, m.Name, t)
			}
		}
	}
	return out
}

func listed(m *schema.Member, t *schema.TypeRef) bool {
	for _, n := range m.Types {
		if n.String() == t.String() {
			return true
		}
	}
	return false
}

func findOrphans(ctx context.Context, r datastore.Reader, checks []OrphanCheck) ([]Orphans, error) {
	var out []Orphans
	for _, c := range checks {
		o := Orphans{Reason: c.Reason, Filter: c.Filter}
		for rel, err := range r.Query(ctx, c.Filter, datastore.Page{}) {
			if err != nil {
				return nil, err
			}
			if o.Count < orphanSample {
				o.Sample = append(o.Sample, rel)
			}
			o.Count++
		}
		if o.Count > 0 {
			out = append(out, o)
		}
	}
	return out, nil
}

// DiffSchemas lists, in plain words, how next differs from prev: added and
// removed definitions, relations and permissions, changed subject types and
// changed expressions. prev may be nil.
func DiffSchemas(prev, next *schema.Schema) []string {
	var out []string
	defs := func(s *schema.Schema) []*schema.Definition {
		if s == nil {
			return nil
		}
		return s.File.Definitions
	}
	for _, d := range defs(prev) {
		if next.Definition(d.Name) == nil {
			out = append(out, fmt.Sprintf("definition %s removed", d.Name))
		}
	}
	for _, d := range defs(next) {
		if prev == nil || prev.Definition(d.Name) == nil {
			out = append(out, fmt.Sprintf("definition %s added", d.Name))
			continue
		}
		for _, m := range prev.Definition(d.Name).Members {
			if next.Member(d.Name, m.Name) == nil {
				out = append(out, fmt.Sprintf("%s %s#%s removed", m.Kind, d.Name, m.Name))
			}
		}
		for _, m := range d.Members {
			old := prev.Member(d.Name, m.Name)
			switch {
			case old == nil:
				out = append(out, fmt.Sprintf("%s %s#%s added", m.Kind, d.Name, m.Name))
			case old.Kind != m.Kind:
				out = append(out, fmt.Sprintf("%s#%s changed from a %s to a %s", d.Name, m.Name, old.Kind, m.Kind))
			case schema.FormatMember(old) != schema.FormatMember(m):
				out = append(out, fmt.Sprintf("%s changed to %s", schema.FormatMember(old), schema.FormatMember(m)))
			}
		}
	}
	return out
}
