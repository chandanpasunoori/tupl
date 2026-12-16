// Package playground is the engine of tupl's browser playground: the
// in-memory evaluator behind a small API that speaks plain structs, for
// site/engine to hand to JavaScript as JSON.
//
// A Session holds one loaded state: a schema and its relationships in an
// in-memory store. Every change in the editors loads a new one; the data is
// small, so a fresh store each time is simpler than patching one.
package playground

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
	"github.com/chandanpasunoori/tupl/validation"
)

// Problem is something wrong at a line and column of an editor's text.
type Problem struct {
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	Msg     string `json:"msg"`
	Warning bool   `json:"warning,omitempty"`
	// Code names a kind of problem the page acts on: schema.CodeNeedsCEL
	// for a caveat this engine, built without CEL, can't compile.
	Code string `json:"code,omitempty"`
}

// Type is what autocomplete knows about a definition.
type Type struct {
	Name        string   `json:"name"`
	Relations   []string `json:"relations"`
	Permissions []string `json:"permissions"`
}

// Loaded reports a load: what's wrong in each editor, and what the
// pickers can offer.
type Loaded struct {
	Schema        []Problem `json:"schema"`
	Relationships []Problem `json:"relationships"`
	Types         []Type    `json:"types"`
	Objects       []string  `json:"objects"`
	Subjects      []string  `json:"subjects"`
	Count         int       `json:"count"`
}

// Session is the playground's current state.
type Session struct {
	z   *tupl.Engine
	err string // why there is no engine: the schema doesn't load
	// now is the moment checks judge expirations at; zero for the time of
	// each check.
	now time.Time
	// context gives caveats' parameters to checks and lookups; assertions
	// carry their own.
	context map[string]any
}

// SetContext sets the caveat context of checks and lookups: a JSON object,
// or empty for none. It returns what's wrong with text, or nothing.
func (s *Session) SetContext(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		s.context = nil
		return ""
	}
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil || m == nil || d.More() {
		return `the context must be a JSON object, such as {"user_ip": "10.0.0.1"}`
	}
	s.context = m
	return ""
}

// SetNow sets the moment checks judge expirations at: an RFC 3339 time, or
// empty for the time of each check. It returns what's wrong with text, or
// nothing.
func (s *Session) SetNow(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		s.now = time.Time{}
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return "now must be an RFC 3339 time, such as 2026-12-31T00:00:00Z"
	}
	s.now = t
	return ""
}

func (s *Session) ctx() context.Context {
	if s.now.IsZero() {
		return context.Background()
	}
	return tupl.WithNow(context.Background(), s.now)
}

const noSchema = "the schema has errors; fix them to run checks"

// The most a load takes: the playground is for trying things, and a page
// that takes anything from a link must not be made to hang.
const (
	MaxSchema        = 256 << 10
	MaxRelationships = 1 << 20
)

// Load replaces the session's state with schema and relationships (one per
// line; blank lines and // comments are skipped).
func (s *Session) Load(schemaText, relationshipsText string) Loaded {
	ctx := context.Background()
	out := Loaded{Schema: []Problem{}, Relationships: []Problem{}, Types: []Type{}, Objects: []string{}, Subjects: []string{}}
	s.z, s.err = nil, noSchema
	if len(schemaText) > MaxSchema {
		out.Schema = []Problem{{Line: 1, Col: 1, Msg: fmt.Sprintf("the schema is over %d KB, the playground's limit", MaxSchema>>10)}}
		return out
	}
	if len(relationshipsText) > MaxRelationships {
		out.Relationships = []Problem{{Line: 1, Col: 1, Msg: fmt.Sprintf("the relationships are over %d MB, the playground's limit", MaxRelationships>>20)}}
		return out
	}
	sch, err := schema.Load(schemaText)
	if err != nil {
		out.Schema = problemsOf(err)
		return out
	}
	for _, w := range sch.Warnings {
		out.Schema = append(out.Schema, Problem{Line: w.Pos.Line, Col: w.Pos.Col, Msg: w.Msg, Warning: true})
	}
	for _, d := range sch.File.Definitions {
		t := Type{Name: d.Name, Relations: []string{}, Permissions: []string{}}
		for _, m := range d.Members {
			if m.Kind == schema.Relation {
				t.Relations = append(t.Relations, m.Name)
			} else {
				t.Permissions = append(t.Permissions, m.Name)
			}
		}
		out.Types = append(out.Types, t)
	}
	z := tupl.New(memory.New())
	if _, err := z.WriteSchema(ctx, schemaText); err != nil {
		out.Schema = append(out.Schema, Problem{Line: 1, Col: 1, Msg: err.Error()})
		return out
	}
	var rels []tupl.Relationship
	objects, subjects := map[string]bool{}, map[string]bool{}
	for i, line := range strings.Split(relationshipsText, "\n") {
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "//") {
			continue
		}
		r, err := tuple.Parse(text)
		if err == nil {
			err = tupl.ValidateRelationship(sch, r)
		}
		if err != nil {
			out.Relationships = append(out.Relationships, Problem{Line: i + 1, Col: 1, Msg: err.Error()})
			continue
		}
		rels = append(rels, r)
		objects[r.Resource.Type+":"+r.Resource.ID] = true
		if r.Subject.ID != tuple.Wildcard {
			objects[r.Subject.Type+":"+r.Subject.ID] = true
		}
		subjects[subjectString(r.Subject)] = true
	}
	// They load as written, expired or not: the checks decide what has
	// expired, at their now.
	if len(rels) > 0 {
		if _, err := z.Grant(tupl.WithNow(ctx, time.UnixMicro(1)), rels...); err != nil {
			out.Relationships = append(out.Relationships, Problem{Line: 1, Col: 1, Msg: err.Error()})
			return out
		}
	}
	s.z, s.err = z, ""
	out.Count = len(rels)
	out.Objects = sortedKeys(objects)
	out.Subjects = sortedKeys(subjects)
	return out
}

func problemsOf(err error) []Problem {
	var es schema.Errors
	if errors.As(err, &es) {
		out := make([]Problem, 0, len(es))
		for _, e := range es {
			out = append(out, Problem{Line: e.Pos.Line, Col: e.Pos.Col, Msg: e.Msg, Code: e.Code})
		}
		return out
	}
	var e *schema.Error
	if errors.As(err, &e) {
		return []Problem{{Line: e.Pos.Line, Col: e.Pos.Col, Msg: e.Msg, Code: e.Code}}
	}
	return []Problem{{Line: 1, Col: 1, Msg: err.Error()}}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func subjectString(s tuple.Subject) string {
	if s.Relation == "" {
		return s.Type + ":" + s.ID
	}
	return s.Type + ":" + s.ID + "#" + s.Relation
}

// Node is an explanation or expansion node, for drawing.
type Node struct {
	Kind         string   `json:"kind"`
	Allowed      bool     `json:"allowed"`
	Conditional  bool     `json:"conditional,omitempty"`
	Object       string   `json:"object,omitempty"`
	Relation     string   `json:"relation,omitempty"`
	Expr         string   `json:"expr,omitempty"`
	Relationship string   `json:"relationship,omitempty"`
	Note         string   `json:"note,omitempty"`
	Subjects     []string `json:"subjects,omitempty"`
	More         int      `json:"more,omitempty"`
	Children     []*Node  `json:"children,omitempty"`
}

func objectString(o tuple.Object) string {
	if o.Type == "" {
		return ""
	}
	return o.Type + ":" + o.ID
}

func explanationNode(e *eval.Explanation) *Node {
	if e == nil {
		return nil
	}
	n := &Node{Kind: string(e.Kind), Allowed: e.Allowed, Conditional: e.Conditional, Object: objectString(e.Object), Relation: e.Relation, Expr: e.Expr,
		Relationship: e.Tuple, Note: e.Note, More: e.More}
	for _, c := range e.Children {
		n.Children = append(n.Children, explanationNode(c))
	}
	return n
}

func treeNode(t *eval.Tree) *Node {
	if t == nil {
		return nil
	}
	n := &Node{Kind: string(t.Kind), Object: objectString(t.Object), Relation: t.Relation, Expr: t.Expr}
	for _, s := range t.Subjects {
		n.Subjects = append(n.Subjects, subjectString(s))
	}
	for _, c := range t.Children {
		n.Children = append(n.Children, treeNode(c))
	}
	return n
}

// Checked is a check's answer and how it was decided.
type Checked struct {
	Allowed bool `json:"allowed"`
	// Result is "allowed", "denied" or "conditional"; Missing, for
	// conditional, the parameters the context lacks.
	Result      string   `json:"result"`
	Missing     []string `json:"missing,omitempty"`
	Explanation *Node    `json:"explanation,omitempty"`
	Text        string   `json:"text,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// resultWord is how the playground names a result.
func resultWord(r tupl.Result) string {
	switch r {
	case tupl.Allowed:
		return "allowed"
	case tupl.Conditional:
		return "conditional"
	}
	return "denied"
}

func (s *Session) request(resource, permission, subject string) (tupl.CheckRequest, error) {
	r, err := tuple.ParseObject(strings.TrimSpace(resource))
	if err != nil {
		return tupl.CheckRequest{}, fmt.Errorf("resource: %w", err)
	}
	sub, err := tuple.ParseSubject(strings.TrimSpace(subject))
	if err != nil {
		return tupl.CheckRequest{}, fmt.Errorf("subject: %w", err)
	}
	return tupl.CheckRequest{Resource: r, Permission: strings.TrimSpace(permission), Subject: sub, Context: s.context}, nil
}

// Check answers whether subject has permission on resource, with the
// explanation.
func (s *Session) Check(resource, permission, subject string) Checked {
	if s.z == nil {
		return Checked{Error: s.err}
	}
	req, err := s.request(resource, permission, subject)
	if err != nil {
		return Checked{Error: err.Error()}
	}
	d, err := s.z.Decide(s.ctx(), req)
	if err != nil {
		return Checked{Error: err.Error()}
	}
	_, why, err := s.z.Explain(s.ctx(), req)
	if err != nil {
		return Checked{Error: err.Error()}
	}
	out := Checked{Allowed: d.Result == tupl.Allowed, Result: resultWord(d.Result), Missing: d.Missing, Explanation: explanationNode(why)}
	if why != nil {
		out.Text = why.String()
	}
	return out
}

// Expanded is the tree of a relation or permission on an object.
type Expanded struct {
	Tree  *Node  `json:"tree,omitempty"`
	Error string `json:"error,omitempty"`
}

// Expand returns how relation on object resolves.
func (s *Session) Expand(object, relation string) Expanded {
	if s.z == nil {
		return Expanded{Error: s.err}
	}
	o, err := tuple.ParseObject(strings.TrimSpace(object))
	if err != nil {
		return Expanded{Error: err.Error()}
	}
	t, err := s.z.Expand(s.ctx(), o.Type, o.ID, strings.TrimSpace(relation))
	if err != nil {
		return Expanded{Error: err.Error()}
	}
	return Expanded{Tree: treeNode(t)}
}

// Found is a lookup's answer.
type Found struct {
	Items []string `json:"items"`
	Error string   `json:"error,omitempty"`
}

// Lookup returns the ids of the resources of resourceType that subject has
// permission on.
func (s *Session) Lookup(resourceType, permission, subject string) Found {
	if s.z == nil {
		return Found{Items: []string{}, Error: s.err}
	}
	sub, err := tuple.ParseSubject(strings.TrimSpace(subject))
	if err != nil {
		return Found{Items: []string{}, Error: err.Error()}
	}
	out := Found{Items: []string{}}
	for id, err := range s.z.Lookup(s.ctx(), tupl.LookupRequest{ResourceType: strings.TrimSpace(resourceType), Permission: strings.TrimSpace(permission), Subject: sub, Context: s.context}) {
		if err != nil {
			return Found{Items: []string{}, Error: err.Error()}
		}
		out.Items = append(out.Items, id)
	}
	return out
}

// LookupSubjects returns the subjects of subjectType that have permission on
// resource; a last one with id * means every other one too.
func (s *Session) LookupSubjects(resource, permission, subjectType string) Found {
	if s.z == nil {
		return Found{Items: []string{}, Error: s.err}
	}
	o, err := tuple.ParseObject(strings.TrimSpace(resource))
	if err != nil {
		return Found{Items: []string{}, Error: err.Error()}
	}
	out := Found{Items: []string{}}
	for sub, err := range s.z.LookupSubjects(s.ctx(), tupl.SubjectsRequest{Resource: o, Permission: strings.TrimSpace(permission), SubjectType: strings.TrimSpace(subjectType), Context: s.context}) {
		if err != nil {
			return Found{Items: []string{}, Error: err.Error()}
		}
		out.Items = append(out.Items, subjectString(tuple.Subject(sub)))
	}
	return out
}

// Assertion is one line of the assertions editor, run.
type Assertion struct {
	Line int    `json:"line"`
	Text string `json:"text"`
	// Want and Got are "allowed", "denied" or "conditional".
	Want  string `json:"want"`
	Got   string `json:"got"`
	Pass  bool   `json:"pass"`
	Error string `json:"error,omitempty"`
}

// Assertions runs each line, "allowed document:readme#view@user:bob",
// "denied document:readme#edit@user:bob" or "conditional ...", each
// optionally ending in "with {context}"; blank lines and // comments are
// skipped. A line's context is its own: the check panel's doesn't apply.
func (s *Session) Assertions(text string) []Assertion {
	out := []Assertion{}
	for i, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "//") {
			continue
		}
		a := Assertion{Line: i + 1, Text: t}
		word, rest, _ := strings.Cut(t, " ")
		switch word {
		case "allowed", "denied", "conditional":
			a.Want = word
		default:
			a.Error = `start the line with "allowed", "denied" or "conditional"`
			out = append(out, a)
			continue
		}
		if s.z == nil {
			a.Error = s.err
			out = append(out, a)
			continue
		}
		req, err := validation.ParseAssertion(strings.TrimSpace(rest))
		if err != nil {
			a.Error = err.Error()
			out = append(out, a)
			continue
		}
		d, err := s.z.Decide(s.ctx(), req)
		if err != nil {
			a.Error = err.Error()
		} else {
			a.Got = resultWord(d.Result)
			a.Pass = a.Got == a.Want
		}
		out = append(out, a)
	}
	return out
}

// Formatted is a schema in the canonical form, or what keeps it from
// parsing.
type Formatted struct {
	Text     string    `json:"text,omitempty"`
	Problems []Problem `json:"problems,omitempty"`
}

// Format writes schemaText the way tupl schema fmt does.
func Format(schemaText string) Formatted {
	f, err := schema.Parse(schemaText)
	if err != nil {
		return Formatted{Problems: problemsOf(err)}
	}
	return Formatted{Text: schema.Format(f)}
}

// Imported is what a validation file holds, in the playground's editors.
type Imported struct {
	Schema        string `json:"schema"`
	Relationships string `json:"relationships"`
	Assertions    string `json:"assertions"`
	Now           string `json:"now"`
	Error         string `json:"error,omitempty"`
}

// ImportYAML reads a validation file (SpiceDB's format, as tupl validate
// reads).
func ImportYAML(text string) Imported {
	f, err := validation.Parse("playground.yaml", []byte(text))
	if err != nil {
		return Imported{Error: err.Error()}
	}
	if f.SchemaFile != "" {
		return Imported{Error: "the file names a schemaFile; paste the schema inline instead"}
	}
	var rels, asserts []string
	for _, it := range f.Relationships {
		if t := strings.TrimSpace(it.Text); t != "" {
			rels = append(rels, t)
		}
	}
	for _, it := range f.AssertTrue {
		asserts = append(asserts, "allowed "+it.Text)
	}
	for _, it := range f.AssertFalse {
		asserts = append(asserts, "denied "+it.Text)
	}
	for _, it := range f.AssertCaveated {
		asserts = append(asserts, "conditional "+it.Text)
	}
	now := ""
	if !f.Now.IsZero() {
		now = f.Now.Format(time.RFC3339Nano)
	}
	return Imported{Schema: f.Schema, Relationships: strings.Join(rels, "\n"), Assertions: strings.Join(asserts, "\n"), Now: now}
}

// ExportYAML writes the editors as a validation file, which tupl validate
// runs in CI.
func ExportYAML(schemaText, relationshipsText, assertionsText, now string) string {
	var yes, no, open []*yaml.Node
	for _, line := range strings.Split(assertionsText, "\n") {
		word, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		rest = strings.TrimSpace(rest)
		switch {
		case rest == "":
		case word == "allowed":
			yes = append(yes, &yaml.Node{Kind: yaml.ScalarNode, Value: rest})
		case word == "denied":
			no = append(no, &yaml.Node{Kind: yaml.ScalarNode, Value: rest})
		case word == "conditional":
			open = append(open, &yaml.Node{Kind: yaml.ScalarNode, Value: rest})
		}
	}
	var rels []string
	for _, line := range strings.Split(relationshipsText, "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "//") {
			rels = append(rels, t)
		}
	}
	text := func(s string) *yaml.Node {
		return &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.LiteralStyle, Value: strings.TrimRight(s, "\n") + "\n"}
	}
	key := func(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: s} }
	list := func(items []*yaml.Node) *yaml.Node { return &yaml.Node{Kind: yaml.SequenceNode, Content: items} }
	root := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		key("schema"), text(schemaText),
		key("relationships"), text(strings.Join(rels, "\n")),
	}}
	if now = strings.TrimSpace(now); now != "" {
		root.Content = append(root.Content, key("now"), key(now))
	}
	if len(yes)+len(no)+len(open) > 0 {
		a := &yaml.Node{Kind: yaml.MappingNode}
		if len(yes) > 0 {
			a.Content = append(a.Content, key("assertTrue"), list(yes))
		}
		if len(no) > 0 {
			a.Content = append(a.Content, key("assertFalse"), list(no))
		}
		if len(open) > 0 {
			a.Content = append(a.Content, key("assertCaveated"), list(open))
		}
		root.Content = append(root.Content, key("assertions"), a)
	}
	b, err := yaml.Marshal(root)
	if err != nil {
		return "# " + err.Error() + "\n"
	}
	return string(b)
}

// Sample is a starting point for the editors.
type Sample struct {
	Name          string `json:"name"`
	Title         string `json:"title"`
	Schema        string `json:"schema"`
	Relationships string `json:"relationships"`
	Assertions    string `json:"assertions"`
	// What the check panel starts with.
	Resource   string `json:"resource"`
	Permission string `json:"permission"`
	Subject    string `json:"subject"`
	// Now, when set, is the moment the sample's checks judge expirations
	// at, so its assertions hold whenever it is opened.
	Now string `json:"now,omitempty"`
	// Context, when set, is the check panel's caveat context.
	Context string `json:"context,omitempty"`
}

// Samples are the playground's starting points.
func Samples() []Sample {
	return slices.Clone(samples)
}
