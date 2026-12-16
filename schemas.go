package tupl

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	// Filter selects them, unless Broad: then it also selects relationships
	// the change leaves allowed, which differ from these only in their
	// expiration or caveat, so it isn't one to delete them with. The API
	// leaves a broad filter out.
	Filter Filter
	Broad  bool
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
			// An exact check is a precondition, checked in the write. One
			// that narrows its filter is checked here, at head, and the
			// write then expects head unmoved.
			var narrow []OrphanCheck
			for _, c := range checks {
				if c.Match != nil {
					narrow = append(narrow, c)
					continue
				}
				w.Preconditions = append(w.Preconditions, datastore.Precondition{Filter: c.Filter, Must: datastore.NoMatch})
			}
			if len(narrow) > 0 {
				found, err := findOrphans(ctx, r, narrow)
				if err != nil {
					return nil, err
				}
				if len(found) > 0 {
					if found, err = findOrphans(ctx, r, checks); err != nil {
						return nil, err
					}
					return nil, &OrphanError{Orphans: found}
				}
				w.IfHead = head
			}
		}
		rev, err := z.ds.WriteSchema(ctx, w)
		switch {
		case errors.Is(err, datastore.ErrSchemaChanged) && attempt == 0:
			continue
		case errors.Is(err, datastore.ErrHeadMoved) && attempt < maxHeadRetries:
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

// maxHeadRetries is how many times a schema write that checked its orphans
// by reading starts again when a write lands between the read and it.
const maxHeadRetries = 5

// OrphanCheck finds one kind of relationship a schema change strands: those
// Filter selects, and of them, when Match is set, those it accepts.
type OrphanCheck struct {
	Filter Filter
	Match  func(Relationship) bool
	Reason string
}

// OrphanChecks returns the checks for every kind of stored relationship the
// change from prev to next would strand: a removed type, as resource or
// subject; a removed relation, or one that became a permission; a removed
// member still used as a subject set; a form of subject (a type, wildcard
// or subject set, with or without an expiration or a caveat) that a
// relation no longer lists; and a stored caveat context that its caveat's
// new parameters no longer fit.
func OrphanChecks(prev, next *schema.Schema) []OrphanCheck {
	if prev == nil {
		return nil
	}
	var out []OrphanCheck
	add := func(f Filter, format string, args ...any) {
		out = append(out, OrphanCheck{Filter: f, Reason: fmt.Sprintf(format, args...)})
	}
	addMatch := func(f Filter, match func(Relationship) bool, format string, args ...any) {
		out = append(out, OrphanCheck{Filter: f, Match: match, Reason: fmt.Sprintf(format, args...)})
	}
	changed := changedCaveats(prev, next)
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
			done := map[string]bool{}
			for _, t := range m.Types {
				f := Filter{ResourceType: d.Name, Relation: m.Name, Subject: shapeFilter(t)}
				switch {
				case listed(nm, t):
					// Still allowed; but a changed caveat may not fit what
					// was stored with it.
					if prog := changed[t.Caveat]; prog != nil {
						addMatch(f, func(r Relationship) bool { return sameForm(r, t) && !fits(prog, r) },
							"caveat %s changed, and stored contexts of %s#%s's %s no longer fit it", t.Caveat, d.Name, m.Name, t)
					}
				case !anyForm(nm, t):
					// No form of this subject is left: the filter is exact,
					// for every form at once.
					if key := shape(t); !done[key] {
						done[key] = true
						add(f, "%s#%s no longer allows %s", d.Name, m.Name, formsOf(m, t))
					}
				default:
					addMatch(f, func(r Relationship) bool { return sameForm(r, t) }, "%s#%s no longer allows %s", d.Name, m.Name, t)
				}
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

// shape is t without its expiration and caveat: the subjects it allows.
func shape(t *schema.TypeRef) string {
	return (&schema.TypeRef{Type: t.Type, Relation: t.Relation, Wildcard: t.Wildcard}).String()
}

// shapeFilter selects the subjects of t's shape.
func shapeFilter(t *schema.TypeRef) *datastore.SubjectFilter {
	sf := &datastore.SubjectFilter{Type: t.Type}
	switch {
	case t.Wildcard:
		sf.ID = "*"
	case t.Relation != "":
		sf.Relation = new(t.Relation)
	default:
		sf.Relation, sf.NonWildcard = new(""), true
	}
	return sf
}

// anyForm reports whether m lists t's shape in any form.
func anyForm(m *schema.Member, t *schema.TypeRef) bool {
	return slices.ContainsFunc(m.Types, func(n *schema.TypeRef) bool { return shape(n) == shape(t) })
}

// formsOf lists the forms of t's shape that m lists.
func formsOf(m *schema.Member, t *schema.TypeRef) string {
	var forms []string
	for _, n := range m.Types {
		if shape(n) == shape(t) {
			forms = append(forms, n.String())
		}
	}
	return strings.Join(forms, ", ")
}

// sameForm reports whether r, of t's shape, has t's form: an expiration if
// and only if t lists one, and t's caveat.
func sameForm(r Relationship, t *schema.TypeRef) bool {
	return (r.Expiration != 0) == t.Expiration && r.Caveat.Name == t.Caveat
}

// changedCaveats returns next's program for each caveat in both schemas
// whose parameters differ.
func changedCaveats(prev, next *schema.Schema) map[string]schema.CaveatProgram {
	out := map[string]schema.CaveatProgram{}
	for _, c := range prev.File.Caveats {
		nc, prog := next.Caveat(c.Name)
		if nc != nil && prog != nil && params(nc) != params(c) {
			out[c.Name] = prog
		}
	}
	return out
}

func params(c *schema.Caveat) string {
	parts := make([]string, len(c.Params))
	for i, p := range c.Params {
		parts[i] = p.Name + " " + p.Type.String()
	}
	return strings.Join(parts, ", ")
}

// fits reports whether r's stored context fits prog's parameters.
func fits(prog schema.CaveatProgram, r Relationship) bool {
	m, err := r.Caveat.ContextMap()
	return err == nil && prog.CheckContext(m) == nil
}

// findOrphans runs checks on r, leaving out what has expired, as the
// stores' preconditions do.
func findOrphans(ctx context.Context, r datastore.Reader, checks []OrphanCheck) ([]Orphans, error) {
	r = datastore.Live(r, NowOf(ctx))
	var out []Orphans
	for _, c := range checks {
		o := Orphans{Reason: c.Reason, Filter: c.Filter, Broad: c.Match != nil}
		for rel, err := range r.Query(ctx, c.Filter, datastore.Page{}) {
			if err != nil {
				return nil, err
			}
			if c.Match != nil && !c.Match(rel) {
				continue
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
