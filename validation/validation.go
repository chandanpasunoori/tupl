// Package validation reads and runs validation files: YAML holding a schema,
// relationships and assertions, in SpiceDB's format, for testing schemas in
// CI.
package validation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Item is a value and the line it came from.
type Item struct {
	Text string
	Line int
}

// File is a parsed validation file.
type File struct {
	Path           string
	Schema         string
	SchemaFile     string
	Relationships  []Item
	AssertTrue     []Item
	AssertFalse    []Item
	AssertCaveated []Item
	// Expected holds the validation section (expected relations).
	Expected []Expected
	// Now is the moment the assertions and expected relations judge
	// expirations at: the file's now key, or zero for when it runs.
	Now time.Time

	schemaLine int // file line of the schema's first line
	schemaCol  int // columns the YAML block strips from each schema line
}

// Parse reads a validation file. path is used in messages and to find
// schemaFile.
func Parse(path string, data []byte) (*File, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	f := &File{Path: path}
	if len(doc.Content) == 0 {
		return nil, fmt.Errorf("%s: empty file", path)
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s:%d: expected a mapping with schema, relationships and assertions", path, root.Line)
	}
	lines := strings.Split(string(data), "\n")
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		bad := func(what string) error { return fmt.Errorf("%s:%d: %s must be %s", path, v.Line, k.Value, what) }
		switch k.Value {
		case "schema":
			if v.Kind != yaml.ScalarNode {
				return nil, bad("text")
			}
			f.Schema = v.Value
			f.schemaLine, f.schemaCol = start(v, lines)
		case "schemaFile":
			if v.Kind != yaml.ScalarNode {
				return nil, bad("a path")
			}
			f.SchemaFile = v.Value
		case "relationships":
			if v.Kind != yaml.ScalarNode {
				return nil, bad("text, one relationship per line")
			}
			f.Relationships = splitLines(v, lines)
		case "assertions":
			if err := f.assertions(v); err != nil {
				return nil, err
			}
		case "now":
			t, err := time.Parse(time.RFC3339Nano, v.Value)
			if v.Kind != yaml.ScalarNode || err != nil {
				return nil, bad("an RFC 3339 time, such as 2026-12-31T00:00:00Z")
			}
			f.Now = t
		case "validation":
			if v.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(v.Content); j += 2 {
					key, list := v.Content[j], v.Content[j+1]
					e := Expected{Key: Item{key.Value, key.Line}}
					if list.Kind != yaml.SequenceNode && list.Tag != "!!null" {
						return nil, fmt.Errorf("%s:%d: %s must be a list of \"[subject] is <object#relation>\"", path, list.Line, key.Value)
					}
					for _, it := range list.Content {
						if it.Kind != yaml.ScalarNode {
							return nil, fmt.Errorf("%s:%d: expected relation entries must be strings", path, it.Line)
						}
						e.Subjects = append(e.Subjects, Item{it.Value, it.Line})
					}
					f.Expected = append(f.Expected, e)
				}
			} else if v.Tag != "!!null" {
				return nil, bad("a mapping")
			}
		default:
			return nil, fmt.Errorf("%s:%d: unknown key %q", path, k.Line, k.Value)
		}
	}
	if f.Schema != "" && f.SchemaFile != "" {
		return nil, fmt.Errorf("%s: set schema or schemaFile, not both", path)
	}
	return f, nil
}

// start returns the line and the stripped indentation of a scalar's content.
func start(v *yaml.Node, lines []string) (line, col int) {
	if v.Style&(yaml.LiteralStyle|yaml.FoldedStyle) == 0 {
		if v.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
			return v.Line, v.Column
		}
		return v.Line, v.Column - 1
	}
	for i := v.Line; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "" {
			return v.Line + 1, len(lines[i]) - len(strings.TrimLeft(lines[i], " "))
		}
	}
	return v.Line + 1, 0
}

func splitLines(v *yaml.Node, lines []string) []Item {
	var out []Item
	if v.Style&yaml.LiteralStyle == 0 {
		for field := range strings.FieldsSeq(v.Value) {
			out = append(out, Item{field, v.Line})
		}
		return out
	}
	first, _ := start(v, lines)
	for i, l := range strings.Split(v.Value, "\n") {
		out = append(out, Item{l, first + i})
	}
	return out
}

func (f *File) assertions(v *yaml.Node) error {
	if v.Tag == "!!null" {
		return nil
	}
	if v.Kind != yaml.MappingNode {
		return fmt.Errorf("%s:%d: assertions must be a mapping", f.Path, v.Line)
	}
	for i := 0; i+1 < len(v.Content); i += 2 {
		k, list := v.Content[i], v.Content[i+1]
		var dst *[]Item
		switch k.Value {
		case "assertTrue":
			dst = &f.AssertTrue
		case "assertFalse":
			dst = &f.AssertFalse
		case "assertCaveated":
			dst = &f.AssertCaveated
		default:
			return fmt.Errorf("%s:%d: unknown assertion kind %q", f.Path, k.Line, k.Value)
		}
		if list.Tag == "!!null" {
			continue
		}
		if list.Kind != yaml.SequenceNode {
			return fmt.Errorf("%s:%d: %s must be a list", f.Path, list.Line, k.Value)
		}
		for _, it := range list.Content {
			if it.Kind != yaml.ScalarNode {
				return fmt.Errorf("%s:%d: %s entries must be relationships", f.Path, it.Line, k.Value)
			}
			*dst = append(*dst, Item{it.Value, it.Line})
		}
	}
	return nil
}

// Options change how a file runs.
type Options struct {
	// SkipExpected skips the validation section (expected relations).
	SkipExpected bool
}

// Problem is one failure, at a position in a file.
type Problem struct {
	File   string
	Line   int
	Col    int
	Msg    string
	Detail string // for failed assertions, the explanation
}

func (p Problem) String() string {
	pos := p.File
	if p.Line > 0 {
		pos += fmt.Sprintf(":%d", p.Line)
		if p.Col > 0 {
			pos += fmt.Sprintf(":%d", p.Col)
		}
	}
	return pos + ": " + p.Msg
}

// Result reports a run. The file passed if Failures is empty.
type Result struct {
	Definitions   int
	Relationships int
	Assertions    int
	Expected      int
	Failures      []Problem
	Warnings      []Problem
}

// Run checks the schema, writes the relationships to an in-memory store and
// evaluates the assertions. Problems in the file are reported in the Result;
// the error is for files that can't be read.
func Run(ctx context.Context, f *File, opts Options) (*Result, error) {
	res := &Result{}
	text, schemaPath, line0, col0 := f.Schema, f.Path, f.schemaLine, f.schemaCol
	if f.SchemaFile != "" {
		p := f.SchemaFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(f.Path), p)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		text, schemaPath, line0, col0 = string(b), p, 1, 0
	}
	fail := func(file string, line, col int, detail, format string, args ...any) {
		res.Failures = append(res.Failures, Problem{File: file, Line: line, Col: col, Msg: fmt.Sprintf(format, args...), Detail: detail})
	}
	if strings.TrimSpace(text) == "" {
		fail(f.Path, 0, 0, "", "no schema: set schema or schemaFile")
		return res, nil
	}
	at := func(e *schema.Error) Problem {
		return Problem{File: schemaPath, Line: line0 + e.Pos.Line - 1, Col: e.Pos.Col + col0, Msg: e.Msg}
	}
	z := tupl.New(memory.New())
	if _, err := z.WriteSchema(ctx, text); err != nil {
		var es schema.Errors
		var e *schema.Error
		switch {
		case errors.As(err, &es):
			for _, x := range es {
				res.Failures = append(res.Failures, at(x))
			}
		case errors.As(err, &e):
			res.Failures = append(res.Failures, at(e))
		default:
			fail(schemaPath, 0, 0, "", "%v", err)
		}
		return res, nil
	}
	s, _, err := z.Schema(ctx)
	if err != nil {
		return nil, err
	}
	res.Definitions = len(s.File.Definitions)
	for _, w := range s.Warnings {
		res.Warnings = append(res.Warnings, at(w))
	}

	seen := map[string]int{}
	var rels []tupl.Relationship
	for _, it := range f.Relationships {
		line := strings.TrimSpace(it.Text)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		r, err := tuple.Parse(line)
		if err == nil {
			err = tupl.ValidateRelationship(s, r)
		}
		if err != nil {
			fail(f.Path, it.Line, 0, "", "%v", err)
			continue
		}
		if prev, dup := seen[r.String()]; dup {
			fail(f.Path, it.Line, 0, "", "%s is listed twice (also on line %d)", r, prev)
			continue
		}
		seen[r.String()] = it.Line
		rels = append(rels, r)
	}
	res.Relationships = len(rels)
	if len(res.Failures) > 0 {
		return res, nil
	}
	// The relationships load as written, expired or not; the assertions
	// and expected relations decide what has expired, at the file's now.
	if len(rels) > 0 {
		if _, err := z.Grant(tupl.WithNow(ctx, time.UnixMicro(1)), rels...); err != nil {
			return nil, err
		}
	}
	now := f.Now
	if now.IsZero() {
		now = time.Now()
	}
	ctx = tupl.WithNow(ctx, now)

	run := func(kind string, items []Item, want tupl.Result) {
		for _, it := range items {
			res.Assertions++
			text := strings.TrimSpace(it.Text)
			c, err := ParseAssertion(text)
			if err != nil {
				fail(f.Path, it.Line, 0, "", "%s: %v", kind, err)
				continue
			}
			d, err := z.Decide(ctx, c)
			switch {
			case err != nil:
				fail(f.Path, it.Line, 0, "", "%s %s: %v", kind, text, err)
			case d.Result != want:
				_, exp, _ := z.Explain(ctx, c)
				fail(f.Path, it.Line, 0, exp.String(), "%s %s failed: got %s", kind, text, resultName(d))
			}
		}
	}
	run("assertTrue", f.AssertTrue, tupl.Allowed)
	run("assertFalse", f.AssertFalse, tupl.Denied)
	run("assertCaveated", f.AssertCaveated, tupl.Conditional)
	if !opts.SkipExpected && len(f.Expected) > 0 {
		snap, err := z.Head(ctx)
		if err != nil {
			return nil, err
		}
		for _, e := range f.Expected {
			res.Expected++
			for _, p := range checkExpected(ctx, snap, e) {
				p.File = f.Path
				res.Failures = append(res.Failures, p)
			}
		}
	}
	return res, nil
}

// checkExpected compares one entry of the validation section with what the
// store computes: the subjects must match exactly, and so must the relations
// each was found through.
func checkExpected(ctx context.Context, snap *tupl.Snapshot, e Expected) []Problem {
	var out []Problem
	fail := func(line int, format string, args ...any) {
		out = append(out, Problem{Line: line, Msg: fmt.Sprintf(format, args...)})
	}
	key := strings.TrimSpace(e.Key.Text)
	objText, rel, ok := strings.Cut(key, "#")
	obj, err := tuple.ParseObject(objText)
	if !ok || err != nil {
		fail(e.Key.Line, "%q: want type:id#relation", key)
		return out
	}
	if snap.Schema().Member(obj.Type, rel) == nil {
		fail(e.Key.Line, "%s: %q has no relation or permission %q", key, obj.Type, rel)
		return out
	}
	computed, err := computeExpected(ctx, snap, obj, rel)
	if err != nil {
		fail(e.Key.Line, "%s: %v", key, err)
		return out
	}
	listed := map[string]bool{}
	for _, it := range e.Subjects {
		x, err := parseEntry(it)
		if err != nil {
			fail(it.Line, "%s: %v", key, err)
			continue
		}
		if listed[x.subject] {
			fail(it.Line, "%s: %s is listed twice", key, x.subject)
			continue
		}
		listed[x.subject] = true
		got, ok := computed[x.subject]
		switch {
		case !ok:
			fail(it.Line, "%s: [%s] is listed, but doesn't have it", key, x.subject)
		case !slices.Equal(got.via, x.via):
			fail(it.Line, "%s: [%s] is %s, not %s", key, x.subject, onrs(got.via), onrs(x.via))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(computed)) {
		if !listed[name] {
			fail(e.Key.Line, "%s: [%s] is %s, but isn't listed", key, name, onrs(computed[name].via))
		}
	}
	return out
}

func onrs(via []string) string {
	parts := make([]string, len(via))
	for i, v := range via {
		parts[i] = "<" + v + ">"
	}
	return strings.Join(parts, "/")
}

// ParseAssertion reads an assertion: "resource#permission@subject",
// optionally followed by " with {context}", a JSON object of caveat
// parameters.
func ParseAssertion(text string) (tupl.CheckRequest, error) {
	rel, ctxText, hasCtx := strings.Cut(text, " with ")
	r, err := tuple.Parse(strings.TrimSpace(rel))
	if err != nil {
		return tupl.CheckRequest{}, err
	}
	c := tupl.CheckRequest{Resource: r.Resource, Permission: r.Relation, Subject: r.Subject}
	if hasCtx {
		d := json.NewDecoder(strings.NewReader(ctxText))
		d.UseNumber()
		if err := d.Decode(&c.Context); err != nil || d.More() {
			return tupl.CheckRequest{}, fmt.Errorf("%s: the context after \"with\" must be a JSON object", text)
		}
	}
	return c, nil
}

// resultName is a decision as the API names it.
func resultName(d tupl.Decision) string {
	switch d.Result {
	case tupl.Allowed:
		return "HAS_PERMISSION"
	case tupl.Conditional:
		return "CONDITIONAL (missing " + strings.Join(d.Missing, ", ") + ")"
	}
	return "NO_PERMISSION"
}
