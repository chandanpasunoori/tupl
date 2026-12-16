package migrate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/client"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
	"github.com/chandanpasunoori/tupl/validation"
)

// batch is how many relationships a snapshot writes at a time.
const batch = 1000

// Source is access to replay against or compare: a snapshot of a schema and
// its relationships in memory, or a listing of the access another system
// allows.
type Source struct {
	// Name says where it came from, for reports.
	Name string
	// Server and Token are the server a snapshot was read from, and the
	// revision it was read at; Server is nil otherwise.
	Server *client.Client
	Token  tupl.Token

	schema *schema.Schema
	store  *memory.Store
	rels   []tuple.Relationship

	// listing is a listing's access, by subject, as resource#permission.
	listing map[tuple.Subject]map[string]bool
	pairs   map[pair]bool
}

// pair is a resource type and one of its permissions.
type pair struct{ typ, perm string }

func (p pair) String() string { return p.typ + "#" + p.perm }

// Snapshot loads a schema and relationships into memory. Each relationship
// must fit the schema.
func Snapshot(ctx context.Context, name, schemaText string, rels iter.Seq2[tuple.Relationship, error]) (*Source, error) {
	store := memory.New()
	z := tupl.New(store)
	if _, err := z.WriteSchema(ctx, schemaText); err != nil {
		return nil, fmt.Errorf("%s: the schema: %w", name, err)
	}
	s := &Source{Name: name, store: store}
	var ops []tupl.WriteOp
	// A snapshot keeps relationships as they are stored, expired ones too:
	// what has expired is decided when it is read, at the run's now.
	load := tupl.WithNow(ctx, time.UnixMicro(1))
	flush := func() error {
		if len(ops) == 0 {
			return nil
		}
		if _, err := z.Write(load, ops...); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		ops = ops[:0]
		return nil
	}
	for r, err := range rels {
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		s.rels = append(s.rels, r)
		ops = append(ops, tupl.Touch(r))
		if len(ops) == batch {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	sch, _, err := z.Schema(ctx)
	if err != nil {
		return nil, err
	}
	s.schema = sch
	return s, nil
}

// FromFile loads a validation file's schema and relationships; its
// assertions are not used.
func FromFile(ctx context.Context, path string) (*Source, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := validation.Parse(path, data)
	if err != nil {
		return nil, err
	}
	text := f.Schema
	if f.SchemaFile != "" {
		p := f.SchemaFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(path), p)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		text = string(b)
	}
	return Snapshot(ctx, path, text, func(yield func(tuple.Relationship, error) bool) {
		for _, it := range f.Relationships {
			r, err := tuple.Parse(it.Text)
			if err != nil {
				err = fmt.Errorf("line %d: %w", it.Line, err)
			}
			if !yield(r, err) {
				return
			}
		}
	})
}

// FromServer reads a server's schema, and every relationship at the same
// revision, into memory. Replay cross-checks a sample of its answers on the
// server at that revision.
func FromServer(ctx context.Context, name string, c *client.Client) (*Source, error) {
	text, tok, err := c.ReadSchema(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: reading the schema: %w", name, err)
	}
	at, ok := c.Using(tupl.Exact(tok)).(*client.Client)
	if !ok {
		return nil, errors.New("a client's view isn't a client")
	}
	var rels []tuple.Relationship
	got, err := at.Export(ctx, func(r tupl.Relationship) error {
		rels = append(rels, r)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s: exporting the relationships: %w", name, err)
	}
	if got != "" && got != tok {
		return nil, fmt.Errorf("%s: the export was read at %s, not at the schema's revision %s", name, got, tok)
	}
	s, err := Snapshot(ctx, fmt.Sprintf("%s at %s", name, tok), text, slicePairs(rels))
	if err != nil {
		return nil, err
	}
	s.Server, s.Token = at, tok
	return s, nil
}

// FromListing reads a listing: every access another system allows, for
// the resource types and permissions it mentions.
func FromListing(name string, r io.Reader) (*Source, error) {
	s := &Source{Name: name, listing: map[tuple.Subject]map[string]bool{}, pairs: map[pair]bool{}}
	for a, err := range ReadListing(r) {
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		c := a.Check
		set := s.listing[c.Subject]
		if set == nil {
			set = map[string]bool{}
			s.listing[c.Subject] = set
		}
		set[c.Resource.String()+"#"+c.Permission] = true
		s.pairs[pair{c.Resource.Type, c.Permission}] = true
	}
	return s, nil
}

// WithSchema returns a snapshot of the same relationships under another
// schema, for comparing a schema change. They must fit it.
func (s *Source) WithSchema(ctx context.Context, name, text string) (*Source, error) {
	if s.listing != nil {
		return nil, fmt.Errorf("%s is a listing; it has no schema to replace", s.Name)
	}
	return Snapshot(ctx, name, text, slicePairs(s.rels))
}

// stripped returns the control for s: its schema with every permission
// made nil and no relationships, or an empty listing of the same pairs.
// Nothing is allowed in it, but a subject set's own relation.
func (s *Source) stripped(ctx context.Context) (*Source, error) {
	if s.listing != nil {
		return &Source{Name: s.Name + ", stripped", listing: map[tuple.Subject]map[string]bool{}, pairs: s.pairs}, nil
	}
	f, err := schema.Parse(s.schema.Text())
	if err != nil {
		return nil, err
	}
	for _, d := range f.Definitions {
		for _, m := range d.Members {
			if m.Kind == schema.Permission {
				m.Expr = &schema.Nil{}
			}
		}
	}
	return Snapshot(ctx, s.Name+", stripped", schema.Format(f), slicePairs(nil))
}

// evaluator returns a new evaluator for a snapshot, at its head. Its memo
// lives as long as it does.
func (s *Source) evaluator(ctx context.Context) (*eval.Evaluator, error) {
	head, err := s.store.Head(ctx)
	if err != nil {
		return nil, err
	}
	return eval.New(s.schema, s.store.At(head), eval.Options{Now: tupl.NowOf(ctx)}), nil
}

// permissions returns the type and permission pairs of s, sorted.
func (s *Source) permissions() []pair {
	var out []pair
	if s.listing != nil {
		for p := range s.pairs {
			out = append(out, p)
		}
	} else {
		for _, d := range s.schema.File.Definitions {
			for _, m := range d.Members {
				if m.Kind == schema.Permission {
					out = append(out, pair{d.Name, m.Name})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b pair) int {
		return cmp.Or(cmp.Compare(a.typ, b.typ), cmp.Compare(a.perm, b.perm))
	})
	return out
}

// subjects calls fn with every subject that s names: in a snapshot's
// relationships, those without a relation and not a wildcard, and the
// types of every wildcard; in a listing, every subject.
func (s *Source) subjects(fn func(sub tuple.Subject), wildcard func(typ string)) {
	if s.listing != nil {
		for sub := range s.listing {
			fn(sub)
		}
		return
	}
	for _, r := range s.rels {
		switch {
		case r.Subject.IsWildcard():
			wildcard(r.Subject.Type)
		case r.Subject.Relation == "":
			fn(r.Subject)
		}
	}
}

func slicePairs(rels []tuple.Relationship) iter.Seq2[tuple.Relationship, error] {
	return func(yield func(tuple.Relationship, error) bool) {
		for _, r := range rels {
			if !yield(r, nil) {
				return
			}
		}
	}
}
