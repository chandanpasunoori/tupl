// Package conformance runs the SDK conformance cases, the JSON files in
// cases/, against an implementation of zbar.API. Every SDK runs the same
// files; this is the Go runner, used for the client package against a real
// server and for the embedded engine. See README.md for the format.
package conformance

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore"
	"github.com/chandanpasunoori/zbar/eval"
	"github.com/chandanpasunoori/zbar/tuple"
)

//go:embed cases/*.json
var files embed.FS

// Case is one case file.
type Case struct {
	File string `json:"-"`
	Name string `json:"name"`
	// Skip names the runners that can't run the case, with why.
	Skip map[string]string `json:"skip"`
	// Server holds flags for zbar serve, such as "max-page-size": 2.
	Server map[string]int `json:"server"`
	// Limits are evaluation limits, max-depth and max-work, that every
	// runner applies: to a server as flags, to the engine with WithLimits.
	Limits        map[string]int `json:"limits"`
	Schema        string         `json:"schema"`
	Relationships []string       `json:"relationships"`
	Steps         []Step         `json:"steps"`
}

// Step is one call and what it must return.
type Step struct {
	Op string `json:"op"`
	// Key is admin, write, read, check, unknown (a well-formed key the
	// server doesn't have) or none. Default admin.
	Key string `json:"key"`
	// Consistency is full (the default), latest, at_least:<token> or
	// exact:<token>, where $name is a token saved by an earlier step.
	Consistency string `json:"consistency"`
	// ExpiredDeadline makes the call with a deadline already past.
	ExpiredDeadline bool `json:"expired_deadline"`
	PageSize        int  `json:"page_size"`
	// Error is the expected code, and Reason the expected reason.
	Error  string `json:"error"`
	Reason string `json:"reason"`
	// Save keeps the token of a write or a schema read under this name.
	Save string          `json:"save"`
	Want json.RawMessage `json:"want"`

	Resource      string   `json:"resource"`
	Permission    string   `json:"permission"`
	Subject       string   `json:"subject"`
	Checks        []Check  `json:"checks"`
	Relationships []string `json:"relationships"`
	Touch         []string `json:"touch"`
	Create        []string `json:"create"`
	Delete        []string `json:"delete"`
	Require       []Filter `json:"require"`
	Forbid        []Filter `json:"forbid"`
	Ensure        []Filter `json:"ensure"`
	EnsureNone    []Filter `json:"ensure_none"`
	Filter        *Filter  `json:"filter"`
	ResourceType  string   `json:"resource_type"`
	SubjectType   string   `json:"subject_type"`
	Relation      string   `json:"relation"`
	Schema        string   `json:"schema"`
	Force         bool     `json:"force"`
	DryRun        bool     `json:"dry_run"`
}

// Check is one item of a check_all step.
type Check struct {
	Resource   string `json:"resource"`
	Permission string `json:"permission"`
	Subject    string `json:"subject"`
}

// Filter is a relationship filter.
type Filter struct {
	ResourceType string         `json:"resource_type"`
	ResourceID   string         `json:"resource_id"`
	Relation     string         `json:"relation"`
	Subject      *SubjectFilter `json:"subject"`
}

// SubjectFilter is the subject part of a filter.
type SubjectFilter struct {
	Type        string  `json:"type"`
	ID          string  `json:"id"`
	Relation    *string `json:"relation"`
	NonWildcard bool    `json:"non_wildcard"`
}

// Cases returns the case files in name order. Unknown fields are errors, so
// a misspelled field can't make a step check nothing.
func Cases() ([]Case, error) {
	names, err := files.ReadDir("cases")
	if err != nil {
		return nil, err
	}
	var out []Case
	for _, n := range names {
		b, err := files.ReadFile(path.Join("cases", n.Name()))
		if err != nil {
			return nil, err
		}
		d := json.NewDecoder(bytes.NewReader(b))
		d.DisallowUnknownFields()
		var c Case
		if err := d.Decode(&c); err != nil {
			return nil, fmt.Errorf("%s: %w", n.Name(), err)
		}
		c.File = n.Name()
		if err := validate(c); err != nil {
			return nil, fmt.Errorf("%s: %w", n.Name(), err)
		}
		out = append(out, c)
	}
	return out, nil
}

// reads are the ops that return something to check; a step of one must say
// what with want or error. read_schema has a default want.
var reads = map[string]bool{"check": true, "check_all": true, "explain": true, "read": true, "lookup": true, "lookup_subjects": true, "expand": true}

// tokenOps return a token a step can save.
var tokenOps = map[string]bool{"grant": true, "revoke": true, "write": true, "write_schema": true, "read_schema": true}

var codes = map[string]bool{}

func init() {
	for _, c := range []zbar.Code{zbar.CodeCanceled, zbar.CodeUnknown, zbar.CodeInvalidArgument, zbar.CodeDeadlineExceeded,
		zbar.CodeNotFound, zbar.CodeAlreadyExists, zbar.CodePermissionDenied, zbar.CodeResourceExhausted,
		zbar.CodeFailedPrecondition, zbar.CodeAborted, zbar.CodeUnimplemented, zbar.CodeInternal, zbar.CodeUnavailable,
		zbar.CodeUnauthenticated} {
		codes[string(c)] = true
	}
}

// validate refuses a case with a step that can't fail: one that checks
// nothing, saves a token its op doesn't return, or names an unknown op,
// code or reason. Every runner then checks something on every step.
func validate(c Case) error {
	for name := range c.Limits {
		if name != "max-depth" && name != "max-work" {
			return fmt.Errorf("limits: unknown limit %q; use max-depth or max-work", name)
		}
	}
	for i, s := range c.Steps {
		switch {
		case !reads[s.Op] && !tokenOps[s.Op]:
			return fmt.Errorf("step %d: unknown op %q", i, s.Op)
		case reads[s.Op] && s.Want == nil && s.Error == "":
			return fmt.Errorf("step %d (%s): it checks nothing; give want or error", i, s.Op)
		case s.Save != "" && !tokenOps[s.Op]:
			return fmt.Errorf("step %d (%s): save, but %s returns no token", i, s.Op, s.Op)
		case s.Error != "" && !codes[s.Error]:
			return fmt.Errorf("step %d (%s): unknown code %q", i, s.Op, s.Error)
		case s.Reason != "" && s.Error == "":
			return fmt.Errorf("step %d (%s): a reason needs an error", i, s.Op)
		case s.Reason != "" && sentinels[s.Reason] == nil:
			return fmt.Errorf("step %d (%s): unknown reason %q", i, s.Op, s.Reason)
		case s.Error != "" && (s.Want != nil || s.Save != ""):
			return fmt.Errorf("step %d (%s): an error step has no want or save", i, s.Op)
		}
	}
	return nil
}

// Target is an implementation to run the cases against.
type Target struct {
	// Name is what the cases' skip lists call it: remote or embedded.
	Name string
	// Open starts a fresh, empty store for c. It returns the API as each
	// key sees it, with page size n (0 for the default).
	Open func(t *testing.T, c Case) func(key string, n int) zbar.API
}

// Run runs every case against target, each in its own subtest.
func Run(t *testing.T, target Target) {
	cases, err := Cases()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(strings.TrimSuffix(c.File, ".json"), func(t *testing.T) {
			if why := c.Skip[target.Name]; why != "" {
				t.Skip(why)
			}
			r := &run{t: t, c: c, api: target.Open(t, c), tokens: map[string]zbar.Token{}}
			r.setup()
			for i, s := range c.Steps {
				r.step(i, s)
			}
		})
	}
}

type run struct {
	t      *testing.T
	c      Case
	api    func(key string, n int) zbar.API
	tokens map[string]zbar.Token
}

func (r *run) setup() {
	ctx, admin := r.t.Context(), r.api("admin", 0)
	if r.c.Schema != "" {
		res, err := admin.WriteSchema(ctx, r.c.Schema)
		if err != nil {
			r.t.Fatalf("%s: schema: %v", r.c.File, err)
		}
		r.tokens["schema"] = res.Token
	}
	if len(r.c.Relationships) > 0 {
		rels, err := parseRels(r.c.Relationships)
		if err != nil {
			r.t.Fatalf("%s: relationships: %v", r.c.File, err)
		}
		tok, err := admin.Grant(ctx, rels...)
		if err != nil {
			r.t.Fatalf("%s: relationships: %v", r.c.File, err)
		}
		r.tokens["setup"] = tok
	}
}

// sentinels are the errors each reason must match with errors.Is, listed
// here apart from the code's own table so a wrong mapping fails.
var sentinels = map[string]error{
	"invalid":              datastore.ErrInvalid,
	"bad_token":            zbar.ErrBadToken,
	"already_exists":       datastore.ErrAlreadyExists,
	"schema_changed":       datastore.ErrSchemaChanged,
	"precondition":         datastore.ErrPrecondition,
	"too_many":             datastore.ErrTooMany,
	"revision_unavailable": datastore.ErrRevisionUnavailable,
	"future_token":         zbar.ErrFutureToken,
	"no_schema":            zbar.ErrNoSchema,
	"orphans":              zbar.ErrOrphans,
	"cycle":                eval.ErrCycle,
	"max_depth":            eval.ErrMaxDepth,
	"max_work":             eval.ErrMaxWork,
}

func (r *run) step(i int, s Step) {
	t := r.t
	where := fmt.Sprintf("%s step %d (%s)", r.c.File, i, s.Op)
	key := s.Key
	if key == "" {
		key = "admin"
	}
	cons, err := r.consistency(s.Consistency)
	if err != nil {
		t.Fatalf("%s: %v", where, err)
	}
	api := r.api(key, s.PageSize).Using(cons)
	ctx := t.Context()
	if s.ExpiredDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancel()
	}
	got, tok, err := r.call(ctx, api, s)
	if s.Error != "" {
		switch {
		case err == nil:
			t.Fatalf("%s: succeeded with %v; want error %s", where, got, s.Error)
		case string(zbar.CodeOf(err)) != s.Error:
			t.Fatalf("%s: error %v has code %s; want %s", where, err, zbar.CodeOf(err), s.Error)
		}
		if s.Reason != "" {
			if sentinel := sentinels[s.Reason]; zbar.ReasonOf(err) != s.Reason || !errors.Is(err, sentinel) {
				t.Fatalf("%s: error %v has reason %q; want %q, matching %v", where, err, zbar.ReasonOf(err), s.Reason, sentinels[s.Reason])
			}
		}
		return
	}
	if err != nil {
		t.Fatalf("%s: %v", where, err)
	}
	if s.Save != "" {
		r.tokens[s.Save] = tok
	}
	if s.Want == nil {
		if s.Op == "read_schema" {
			s.Want, _ = json.Marshal(r.c.Schema)
		} else {
			return
		}
	}
	var want any
	if err := json.Unmarshal(s.Want, &want); err != nil {
		t.Fatalf("%s: want: %v", where, err)
	}
	b, _ := json.Marshal(got)
	var gotJSON any
	_ = json.Unmarshal(b, &gotJSON)
	if !reflect.DeepEqual(gotJSON, want) {
		t.Fatalf("%s: got %s; want %s", where, b, s.Want)
	}
}

func (r *run) consistency(s string) (zbar.Consistency, error) {
	mode, tok, _ := strings.Cut(s, ":")
	if name, ok := strings.CutPrefix(tok, "$"); ok {
		saved, ok := r.tokens[name]
		if !ok {
			return zbar.Consistency{}, fmt.Errorf("no token saved as %q", name)
		}
		tok = string(saved)
	}
	switch mode {
	case "", "full":
		return zbar.Full(), nil
	case "latest":
		return zbar.Latest(), nil
	case "at_least":
		return zbar.AtLeast(zbar.Token(tok)), nil
	case "exact":
		return zbar.Exact(zbar.Token(tok)), nil
	}
	return zbar.Consistency{}, fmt.Errorf("unknown consistency %q", s)
}

// call makes the step's call. It returns what to compare with want, and the
// token to save.
func (r *run) call(ctx context.Context, api zbar.API, s Step) (any, zbar.Token, error) {
	switch s.Op {
	case "check":
		c, err := checkOf(Check{s.Resource, s.Permission, s.Subject})
		if err != nil {
			return nil, "", err
		}
		ok, err := api.Check(ctx, c)
		return ok, "", err
	case "check_all":
		var cs []zbar.CheckRequest
		for _, x := range s.Checks {
			c, err := checkOf(x)
			if err != nil {
				return nil, "", err
			}
			cs = append(cs, c)
		}
		out, err := api.CheckAll(ctx, cs...)
		return out, "", err
	case "explain":
		c, err := checkOf(Check{s.Resource, s.Permission, s.Subject})
		if err != nil {
			return nil, "", err
		}
		ok, exp, err := api.Explain(ctx, c)
		if err != nil {
			return nil, "", err
		}
		found := map[string]bool{}
		var walk func(*zbar.Explanation)
		walk = func(e *zbar.Explanation) {
			if e == nil {
				return
			}
			if e.Tuple != "" {
				found[e.Tuple] = true
			}
			for _, c := range e.Children {
				walk(c)
			}
		}
		walk(exp)
		for _, rel := range s.Relationships {
			if !found[rel] {
				return nil, "", fmt.Errorf("the explanation doesn't show %s; it shows %v", rel, keys(found))
			}
		}
		return ok, "", nil
	case "grant", "revoke":
		rels, err := parseRels(s.Relationships)
		if err != nil {
			return nil, "", err
		}
		if s.Op == "grant" {
			tok, err := api.Grant(ctx, rels...)
			return nil, tok, err
		}
		tok, err := api.Revoke(ctx, rels...)
		return nil, tok, err
	case "write":
		var ops []zbar.WriteOp
		for _, u := range []struct {
			rels []string
			op   func(...zbar.Relationship) zbar.WriteOp
		}{{s.Touch, zbar.Touch}, {s.Create, zbar.Create}, {s.Delete, zbar.Delete}} {
			if len(u.rels) == 0 {
				continue
			}
			rels, err := parseRels(u.rels)
			if err != nil {
				return nil, "", err
			}
			ops = append(ops, u.op(rels...))
		}
		for _, c := range []struct {
			fs []Filter
			op func(zbar.Filter) zbar.WriteOp
		}{{s.Require, zbar.Require}, {s.Forbid, zbar.Forbid}, {s.Ensure, zbar.Ensure}, {s.EnsureNone, zbar.EnsureNone}} {
			for _, f := range c.fs {
				ops = append(ops, c.op(f.filter()))
			}
		}
		tok, err := api.Write(ctx, ops...)
		return nil, tok, err
	case "read":
		if s.Filter == nil {
			return nil, "", errors.New("read needs a filter")
		}
		return collect(api.Read(ctx, s.Filter.filter()), tuple.Relationship.String)
	case "lookup":
		sub, err := tuple.ParseSubject(s.Subject)
		if err != nil {
			return nil, "", err
		}
		l := zbar.Subject(sub).Can(s.Permission).All(s.ResourceType)
		return collect(api.Lookup(ctx, l), func(id string) string { return id })
	case "lookup_subjects":
		res, err := tuple.ParseObject(s.Resource)
		if err != nil {
			return nil, "", err
		}
		l := zbar.Subjects(s.SubjectType).Can(s.Permission).On(res.Type, res.ID)
		return collect(api.LookupSubjects(ctx, l), zbar.Subject.String)
	case "expand":
		res, err := tuple.ParseObject(s.Resource)
		if err != nil {
			return nil, "", err
		}
		tree, err := api.Expand(ctx, res.Type, res.ID, s.Relation)
		if err != nil {
			return nil, "", err
		}
		found := map[string]bool{}
		var walk func(*zbar.Tree)
		walk = func(n *zbar.Tree) {
			for _, sub := range n.Subjects {
				found[sub.String()] = true
			}
			for _, c := range n.Children {
				walk(c)
			}
		}
		walk(tree)
		return keys(found), "", nil
	case "read_schema":
		text, tok, err := api.ReadSchema(ctx)
		return text, tok, err
	case "write_schema":
		var opts []zbar.SchemaOption
		if s.Force {
			opts = append(opts, zbar.Force())
		}
		if s.DryRun {
			opts = append(opts, zbar.DryRun())
		}
		res, err := api.WriteSchema(ctx, s.Schema, opts...)
		if err != nil {
			return nil, "", err
		}
		orphans := 0
		for _, o := range res.Orphans {
			orphans += o.Count
		}
		return map[string]int{"orphans": orphans, "warnings": len(res.Warnings)}, res.Token, nil
	}
	return nil, "", fmt.Errorf("unknown op %q in the case file", s.Op)
}

func collect[T any](seq iter.Seq2[T, error], str func(T) string) (any, zbar.Token, error) {
	out := []string{}
	for v, err := range seq {
		if err != nil {
			return nil, "", err
		}
		out = append(out, str(v))
	}
	return out, "", nil
}

func checkOf(c Check) (zbar.CheckRequest, error) {
	res, err := tuple.ParseObject(c.Resource)
	if err != nil {
		return zbar.CheckRequest{}, err
	}
	sub, err := tuple.ParseSubject(c.Subject)
	if err != nil {
		return zbar.CheckRequest{}, err
	}
	return zbar.Subject(sub).Can(c.Permission).On(res.Type, res.ID), nil
}

func parseRels(ss []string) ([]zbar.Relationship, error) {
	out := make([]zbar.Relationship, len(ss))
	for i, s := range ss {
		r, err := tuple.Parse(s)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}

func (f Filter) filter() zbar.Filter {
	out := zbar.Filter{ResourceType: f.ResourceType, ResourceID: f.ResourceID, Relation: f.Relation}
	if s := f.Subject; s != nil {
		out.Subject = &datastore.SubjectFilter{Type: s.Type, ID: s.ID, Relation: s.Relation, NonWildcard: s.NonWildcard}
	}
	return out
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
