package eval

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

const sampleSchema = `
definition user {}

definition team {
  relation member: user | team#member
}

definition folder {
  relation parent: folder
  relation owner: user
  relation viewer: user | user:* | team#member
  permission view = viewer + owner + parent->view
  permission edit = owner + parent->edit
}

definition document {
  relation parent: folder
  relation owner: user
  relation editor: user | team#member
  relation viewer: user | team#member
  relation banned: user
  permission edit = owner + editor + parent->edit
  permission view = (viewer + edit + parent->view) - banned
}
`

type env struct {
	t      *testing.T
	schema *schema.Schema
	ds     *memory.Store
	opts   Options
}

func newEnv(t *testing.T, src string, rels ...string) *env {
	t.Helper()
	s, err := schema.Load(src)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, schema: s, ds: memory.New()}
	e.write(datastore.Touch, rels...)
	return e
}

func (e *env) write(op datastore.Op, rels ...string) datastore.Revision {
	e.t.Helper()
	var ups []datastore.Update
	for _, r := range rels {
		ups = append(ups, datastore.Update{Op: op, Rel: tuple.MustParse(r)})
	}
	rev, err := e.ds.Write(context.Background(), datastore.WriteRequest{Updates: ups})
	if err != nil {
		e.t.Fatal(err)
	}
	return rev
}

func (e *env) head() datastore.Revision {
	h, err := e.ds.Head(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

func (e *env) evaluator() *Evaluator { return New(e.schema, e.ds.At(e.head()), e.opts) }

func req(s string) Request {
	r, err := tuple.Parse(s)
	if err != nil {
		panic(err)
	}
	return Request{Resource: r.Resource, Permission: r.Relation, Subject: r.Subject}
}

func (e *env) check(s string) (Result, error) {
	return e.evaluator().Check(context.Background(), req(s))
}

func (e *env) expect(want Result, checks ...string) {
	e.t.Helper()
	for _, c := range checks {
		got, err := e.check(c)
		if err != nil {
			e.t.Fatalf("%s: %v", c, err)
		}
		if got != want {
			e.t.Errorf("%s: got %v, want %v", c, got, want)
		}
	}
}

func TestSample(t *testing.T) {
	e := newEnv(t, sampleSchema,
		"team:eng#member@user:alice",
		"team:all#member@team:eng#member",
		"team:all#member@user:dan",
		"folder:root#owner@user:olga",
		"folder:eng#parent@folder:root",
		"folder:eng#viewer@team:all#member",
		"folder:public#viewer@user:*",
		"document:readme#parent@folder:eng",
		"document:readme#editor@user:bob",
		"document:readme#banned@user:dan",
		"document:pub#parent@folder:public",
		"document:pub#banned@user:dan",
	)
	e.expect(Allowed,
		"document:readme#edit@user:bob",
		"document:readme#view@user:bob",
		"document:readme#edit@user:olga",
		"document:readme#view@user:olga",
		"document:readme#view@user:alice",
		"folder:eng#view@team:eng#member",
		"document:pub#view@user:zed",
		"folder:eng#view@team:all#member",
		"team:all#member@user:alice",
		"team:eng#member@team:eng#member",
	)
	e.expect(Denied,
		"document:readme#edit@user:alice",
		"document:readme#view@user:dan",
		"document:readme#view@user:zed",
		"document:pub#view@user:dan",
		"document:readme#view@team:eng",
		"document:readme#banned@user:bob",
		"folder:eng#edit@user:alice",
	)
}

// SpiceDB's precedence: viewer + editor - banned is (viewer + editor) - banned.
func TestBannedViewerIsDenied(t *testing.T) {
	e := newEnv(t, `definition user {}
definition doc {
  relation viewer: user
  relation editor: user
  relation banned: user
  permission view = viewer + editor - banned
}`, "doc:1#viewer@user:v", "doc:1#editor@user:ed", "doc:1#banned@user:v", "doc:1#banned@user:ed")
	e.expect(Denied, "doc:1#view@user:v", "doc:1#view@user:ed")
}

func TestTypedSubjects(t *testing.T) {
	e := newEnv(t, `definition user {}
definition service {}
definition doc {
  relation viewer: user | service | user:*
  relation self_service: service
  permission view = viewer
}`, "doc:1#viewer@service:alice", "doc:2#viewer@user:alice", "doc:3#viewer@user:*", "doc:1#self_service@service:alice")
	e.expect(Denied, "doc:1#view@user:alice", "doc:2#view@service:alice", "doc:3#view@service:alice", "doc:1#self_service@user:alice")
	e.expect(Allowed, "doc:1#view@service:alice", "doc:2#view@user:alice", "doc:3#view@user:alice", "doc:3#view@user:service")
}

// A wildcard grants only where the schema lists type:*, even when a wildcard
// relationship reached the store some other way.
func TestWildcardOnlyWhereAllowed(t *testing.T) {
	e := newEnv(t, `definition user {}
definition team { relation member: user }
definition doc {
  relation viewer: user
  relation public: user:*
  relation group: team#member
  relation teams: team:* | team#member
  permission view = viewer + public + group
}`, "doc:1#viewer@user:*", "doc:2#public@user:*", "doc:3#group@user:*", "doc:4#viewer@team:t#member",
		"team:t#member@user:alice", "doc:5#teams@team:*")
	e.expect(Denied, "doc:1#view@user:alice", "doc:1#viewer@user:alice", "doc:3#view@user:alice", "doc:4#view@user:alice",
		"doc:5#teams@team:t#member", "doc:5#teams@user:alice")
	e.expect(Allowed, "doc:2#view@user:alice", "doc:5#teams@team:t")
}

func TestMoveEndsOldAccessAtOnce(t *testing.T) {
	e := newEnv(t, sampleSchema,
		"folder:old#viewer@user:olduser",
		"folder:new#viewer@user:newuser",
		"document:d#parent@folder:old",
	)
	before := e.head()
	e.expect(Allowed, "document:d#view@user:olduser")
	e.expect(Denied, "document:d#view@user:newuser")
	rev, err := e.ds.Write(context.Background(), datastore.WriteRequest{Updates: []datastore.Update{
		{Op: datastore.Delete, Rel: tuple.MustParse("document:d#parent@folder:old")},
		{Op: datastore.Touch, Rel: tuple.MustParse("document:d#parent@folder:new")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	at := func(r datastore.Revision, s string) Result {
		got, err := New(e.schema, e.ds.At(r), Options{}).Check(context.Background(), req(s))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if at(rev, "document:d#view@user:olduser") != Denied || at(rev, "document:d#view@user:newuser") != Allowed {
		t.Fatal("after the move, access must follow the new parent only")
	}
	if at(before, "document:d#view@user:olduser") != Allowed {
		t.Fatal("a read pinned before the move should see the old parent")
	}
}

var errBoom = errors.New("disk on fire")

type faultyReader struct {
	datastore.Reader
	fail func(datastore.Filter) bool
	hits *int
}

func (r faultyReader) Query(ctx context.Context, f datastore.Filter, p datastore.Page) iter.Seq2[tuple.Relationship, error] {
	if r.fail(f) {
		*r.hits++
		return func(yield func(tuple.Relationship, error) bool) { yield(tuple.Relationship{}, errBoom) }
	}
	return r.Reader.Query(ctx, f, p)
}

// A datastore error on any query a check needs makes the check fail with
// that error, never "allowed".
func TestDatastoreErrorsFailClosed(t *testing.T) {
	e := newEnv(t, sampleSchema,
		"document:d#viewer@user:alice",
		"document:d#parent@folder:f",
		"folder:f#viewer@team:t#member",
		"team:t#member@user:carol",
	)
	reader := e.ds.At(e.head())
	cases := []struct {
		name   string
		fail   func(datastore.Filter) bool
		checks []string
	}{
		{"every query", func(datastore.Filter) bool { return true },
			[]string{"document:d#view@user:alice", "document:d#view@user:carol", "document:d#view@user:bob"}},
		{"the banned lookup", func(f datastore.Filter) bool { return f.Relation == "banned" },
			[]string{"document:d#view@user:alice", "document:d#view@user:carol"}},
		{"the parent lookup", func(f datastore.Filter) bool { return f.Relation == "parent" },
			[]string{"document:d#view@user:carol", "document:d#edit@user:alice"}},
		{"team membership", func(f datastore.Filter) bool { return f.ResourceType == "team" },
			[]string{"document:d#view@user:carol", "folder:f#view@user:carol"}},
	}
	for _, c := range cases {
		hits := 0
		ev := New(e.schema, faultyReader{reader, c.fail, &hits}, Options{})
		for _, ch := range c.checks {
			before := hits
			got, err := ev.Check(context.Background(), req(ch))
			if hits == before {
				t.Fatalf("%s, %s: the failing query was never made, so the test proves nothing", c.name, ch)
			}
			if !errors.Is(err, errBoom) || got != Denied {
				t.Errorf("%s failing, %s: got %v, %v; want Denied with the error", c.name, ch, got, err)
			}
			_, exp, err := ev.Explain(context.Background(), req(ch))
			if !errors.Is(err, errBoom) || exp != nil {
				t.Errorf("%s failing, explain %s: %v, %v", c.name, ch, exp, err)
			}
		}
	}
}

func TestInvalidRequests(t *testing.T) {
	e := newEnv(t, sampleSchema)
	for _, c := range []string{
		"document:readme#view@user:*",
		"nope:readme#view@user:alice",
		"document:readme#nope@user:alice",
		"document:readme#view@nope:alice",
		"document:readme#view@team:eng#nope",
	} {
		got, err := e.check(c)
		if !errors.Is(err, datastore.ErrInvalid) || got != Denied {
			t.Errorf("%s: got %v, %v; want ErrInvalid", c, got, err)
		}
	}
}

func chain(n int) []string {
	var rels []string
	for i := 1; i < n; i++ {
		rels = append(rels, fmt.Sprintf("folder:f%d#parent@folder:f%d", i, i-1))
	}
	return append(rels, "folder:f0#viewer@user:alice")
}

func TestMaxDepth(t *testing.T) {
	e := newEnv(t, sampleSchema, chain(60)...)
	e.expect(Allowed, "folder:f40#view@user:alice")
	_, err := e.check("folder:f59#view@user:alice")
	if !errors.Is(err, ErrMaxDepth) || !strings.Contains(err.Error(), "(50)") {
		t.Fatalf("got %v, want ErrMaxDepth naming the limit", err)
	}
	e.opts.MaxDepth = 200
	e.expect(Allowed, "folder:f59#view@user:alice")
}

func TestMaxWork(t *testing.T) {
	rels := []string{}
	for i := range 50 {
		rels = append(rels, fmt.Sprintf("folder:root#parent@folder:p%d", i))
	}
	e := newEnv(t, sampleSchema, rels...)
	e.opts.MaxWork = 20
	_, err := e.check("folder:root#view@user:alice")
	if !errors.Is(err, ErrMaxWork) {
		t.Fatalf("got %v, want ErrMaxWork", err)
	}
	e.opts.MaxWork = 0
	e.expect(Denied, "folder:root#view@user:alice")
}

func TestCyclicParents(t *testing.T) {
	e := newEnv(t, sampleSchema,
		"folder:a#parent@folder:b",
		"folder:b#parent@folder:c",
		"folder:c#parent@folder:a",
		"folder:b#viewer@user:alice",
		"team:x#member@team:y#member",
		"team:y#member@team:x#member",
		"team:y#member@user:bob",
	)
	e.expect(Allowed, "folder:a#view@user:alice", "folder:c#view@user:alice", "team:x#member@user:bob")
	e.expect(Denied, "folder:a#view@user:zed", "folder:a#edit@user:alice", "team:x#member@user:zed")
}

// Groups that include each other, on the right side of "-", are ordinary
// data: the cycle is wholly inside the subtracted side.
func TestCycleInsideExclusion(t *testing.T) {
	e := newEnv(t, `definition user {}
definition group { relation member: user | group#member }
definition doc {
  relation viewer: user
  relation banned: user | group#member
  permission view = viewer - banned
}`,
		"group:g1#member@group:g2#member",
		"group:g2#member@group:g1#member",
		"group:g2#member@user:mallory",
		"doc:1#banned@group:g1#member",
		"doc:1#viewer@user:mallory",
		"doc:1#viewer@user:alice",
	)
	e.expect(Allowed, "doc:1#view@user:alice")
	e.expect(Denied, "doc:1#view@user:mallory", "doc:1#view@user:nobody")
}

const undefinedSchema = `definition user {}
definition node {
  relation a: user
  relation b: user
  relation link: node
  permission c = link->q
  permission q = b - c
  permission p1 = a + q
  permission p2 = q + a
}`

// q = b - link->q on a node linked to itself has no defined value for a
// subject in b.
func TestUndefined(t *testing.T) {
	e := newEnv(t, undefinedSchema, "node:x#link@node:x", "node:x#b@user:bob", "node:x#a@user:alice", "node:x#b@user:alice")
	for _, c := range []string{"node:x#q@user:bob", "node:x#p1@user:bob", "node:x#p2@user:bob", "node:x#c@user:bob"} {
		got, err := e.check(c)
		if !errors.Is(err, ErrCycle) || got != Denied {
			t.Errorf("%s: got %v, %v; want ErrCycle", c, got, err)
		}
	}
	e.expect(Denied, "node:x#q@user:nobody", "node:x#p1@user:nobody")
}

// The answer doesn't depend on which side of a union is evaluated first: a
// true operand wins even when the other one is undefined.
func TestOrderIndependent(t *testing.T) {
	e := newEnv(t, undefinedSchema, "node:x#link@node:x", "node:x#a@user:alice", "node:x#b@user:alice")
	e.expect(Allowed, "node:x#p1@user:alice", "node:x#p2@user:alice")
	ev := e.evaluator()
	for _, c := range []string{"node:x#p2@user:alice", "node:x#p1@user:alice"} {
		got, err := ev.Check(context.Background(), req(c))
		if err != nil || got != Allowed {
			t.Fatalf("%s: %v, %v", c, got, err)
		}
	}
	if ev.Stats().Solved != 1 {
		t.Fatalf("p2 evaluates q first, so the solver should run once; ran %d times", ev.Stats().Solved)
	}
	_, err := ev.Check(context.Background(), req("node:x#q@user:alice"))
	if !errors.Is(err, ErrCycle) {
		t.Fatalf("q on its own is undefined: %v", err)
	}
}

// A wildcard grant decides a check that needs the solver.
func TestSolverWildcard(t *testing.T) {
	src := strings.Replace(undefinedSchema, "relation a: user", "relation a: user | user:*", 1)
	e := newEnv(t, src, "node:x#link@node:x", "node:x#a@user:*", "node:x#b@user:alice")
	ev := e.evaluator()
	got, err := ev.Check(context.Background(), req("node:x#p2@user:alice"))
	if err != nil || got != Allowed || ev.Stats().Solved != 1 {
		t.Fatalf("got %v, %v after %d solver runs; want allowed through user:*, solved once", got, err, ev.Stats().Solved)
	}
}

// The solver has the same work limit as the search.
func TestSolverMaxWork(t *testing.T) {
	rels := []string{"node:x#link@node:x", "node:x#b@user:bob"}
	for i := range 30 {
		y := fmt.Sprintf("node:y%02d", i)
		rels = append(rels, "node:x#link@"+y, y+"#b@user:bob", y+"#link@node:x")
	}
	e := newEnv(t, undefinedSchema, rels...)
	e.opts.MaxWork = 20
	ev := e.evaluator()
	_, err := ev.Check(context.Background(), req("node:x#p2@user:bob"))
	if !errors.Is(err, ErrMaxWork) || ev.Stats().Solved != 1 {
		t.Fatalf("got %v after %d solver runs; want ErrMaxWork from the solver", err, ev.Stats().Solved)
	}
	e.opts.MaxWork = 0
	if _, err := e.check("node:x#p2@user:bob"); !errors.Is(err, ErrCycle) {
		t.Fatalf("without the limit: %v, want ErrCycle", err)
	}
}

func TestArrowOverSubjectSet(t *testing.T) {
	e := newEnv(t, `definition user {}
definition group {
  relation member: user
  relation admin: user
  permission view = admin
}
definition doc {
  relation parent: group#member
  permission view = parent->view
}`, "doc:1#parent@group:g#member", "group:g#admin@user:alice", "group:g#member@user:bob")
	e.expect(Allowed, "doc:1#view@user:alice")
	e.expect(Denied, "doc:1#view@user:bob")
}

func TestBulkCheck(t *testing.T) {
	e := newEnv(t, sampleSchema, "document:d#owner@user:alice")
	out := e.evaluator().BulkCheck(context.Background(), []Request{
		req("document:d#edit@user:alice"),
		req("document:d#edit@user:bob"),
		req("document:d#nope@user:bob"),
		req("document:d#view@user:alice"),
	})
	want := []Result{Allowed, Denied, Denied, Allowed}
	for i, o := range out {
		if o.Result != want[i] || (i == 2) != (o.Err != nil) {
			t.Errorf("item %d: %+v", i, o)
		}
	}
	if !errors.Is(out[2].Err, datastore.ErrInvalid) {
		t.Errorf("item 2: %v", out[2].Err)
	}
}

func TestExplainAllowed(t *testing.T) {
	e := newEnv(t, sampleSchema,
		"team:eng#member@user:alice",
		"folder:eng#viewer@team:eng#member",
		"document:readme#parent@folder:eng",
		"document:readme#viewer@user:bob",
	)
	want := `✓ document:readme#view = (viewer + edit + parent->view) - banned
  ✓ (viewer + edit + parent->view) - banned
    ✓ viewer + edit + parent->view
      ✓ parent->view
        ✓ document:readme#parent@folder:eng
          ✓ folder:eng#view = viewer + owner + parent->view
            ✓ viewer + owner + parent->view
              ✓ folder:eng#viewer
                ✓ folder:eng#viewer@team:eng#member
                  ✓ team:eng#member
                    ✓ team:eng#member@user:alice
    ✗ document:readme#banned (no relationship grants user:alice)
`
	got, exp, err := e.evaluator().Explain(context.Background(), req("document:readme#view@user:alice"))
	if err != nil || got != Allowed {
		t.Fatal(got, err)
	}
	if exp.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", exp, want)
	}
}

func TestExplainDenied(t *testing.T) {
	e := newEnv(t, sampleSchema,
		"document:readme#viewer@user:dan",
		"document:readme#banned@user:dan",
		"document:readme#parent@folder:a",
	)
	want := `✗ document:readme#view = (viewer + edit + parent->view) - banned
  ✗ (viewer + edit + parent->view) - banned
    ✓ viewer + edit + parent->view
      ✓ document:readme#viewer
        ✓ document:readme#viewer@user:dan
    ✓ document:readme#banned
      ✓ document:readme#banned@user:dan
`
	got, exp, err := e.evaluator().Explain(context.Background(), req("document:readme#view@user:dan"))
	if err != nil || got != Denied {
		t.Fatal(got, err)
	}
	if exp.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", exp, want)
	}
	want = `✗ document:readme#edit = owner + editor + parent->edit
  ✗ owner + editor + parent->edit
    ✗ document:readme#owner (no relationship grants user:zed)
    ✗ document:readme#editor (no relationship grants user:zed)
    ✗ parent->edit
      ✗ document:readme#parent@folder:a
        ✗ folder:a#edit = owner + parent->edit
          ✗ owner + parent->edit
            ✗ folder:a#owner (no relationship grants user:zed)
            ✗ parent->edit (no parent relationships)
`
	_, exp, err = e.evaluator().Explain(context.Background(), req("document:readme#edit@user:zed"))
	if err != nil {
		t.Fatal(err)
	}
	if exp.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", exp, want)
	}
}

// Explain picks the first granting path in schema order and key order, so
// the output doesn't depend on the order relationships were written.
func TestExplainDeterministic(t *testing.T) {
	rels := []string{
		"document:d#viewer@user:alice",
		"document:d#owner@user:alice",
		"document:d#parent@folder:b",
		"document:d#parent@folder:a",
		"folder:a#viewer@user:alice",
		"folder:b#viewer@user:alice",
	}
	var outs []string
	for i := range rels {
		rotated := append(append([]string{}, rels[i:]...), rels[:i]...)
		e := newEnv(t, sampleSchema)
		for _, r := range rotated {
			e.write(datastore.Touch, r)
		}
		_, exp, err := e.evaluator().Explain(context.Background(), req("document:d#view@user:alice"))
		if err != nil {
			t.Fatal(err)
		}
		outs = append(outs, exp.String())
	}
	for _, o := range outs[1:] {
		if o != outs[0] {
			t.Fatalf("explanations differ:\n%s\n%s", outs[0], o)
		}
	}
	if !strings.Contains(outs[0], "document:d#viewer@user:alice") || strings.Contains(outs[0], "owner@") {
		t.Fatalf("expected the viewer path, first in schema order:\n%s", outs[0])
	}
}

func TestExplainCycleSolved(t *testing.T) {
	e := newEnv(t, undefinedSchema, "node:x#link@node:x", "node:x#a@user:alice", "node:x#b@user:alice")
	got, exp, err := e.evaluator().Explain(context.Background(), req("node:x#p2@user:alice"))
	if err != nil || got != Allowed || exp.Kind != KindFixpoint || !exp.Allowed {
		t.Fatalf("%v %v %v", got, exp, err)
	}
}

func TestExpand(t *testing.T) {
	e := newEnv(t, sampleSchema,
		"document:readme#parent@folder:eng",
		"document:readme#viewer@user:bob",
		"document:readme#viewer@team:eng#member",
		"document:readme#viewer@user:*",
		"document:readme#banned@user:dan",
		"folder:eng#viewer@user:*",
		"folder:eng#parent@folder:eng",
	)
	want := `document:readme#view = (viewer + edit + parent->view) - banned
  exclusion: (viewer + edit + parent->view) - banned
    union: viewer + edit + parent->view
      document:readme#viewer: [team:eng#member, user:bob]
      document:readme#edit = owner + editor + parent->edit
        union: owner + editor + parent->edit
          document:readme#owner: []
          document:readme#editor: []
          arrow: parent->edit
            folder:eng#edit = owner + parent->edit
              union: owner + parent->edit
                folder:eng#owner: []
                arrow: parent->edit
                  folder:eng#edit (cycle)
      arrow: parent->view
        folder:eng#view = viewer + owner + parent->view
          union: viewer + owner + parent->view
            folder:eng#viewer: [user:*]
            folder:eng#owner: []
            arrow: parent->view
              folder:eng#view (cycle)
    document:readme#banned: [user:dan]
`
	tree, err := e.evaluator().Expand(context.Background(), tuple.Object{Type: "document", ID: "readme"}, "view")
	if err != nil {
		t.Fatal(err)
	}
	if tree.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", tree, want)
	}
	if _, err := e.evaluator().Expand(context.Background(), tuple.Object{Type: "document", ID: "readme"}, "nope"); !errors.Is(err, datastore.ErrInvalid) {
		t.Fatalf("got %v", err)
	}
	deep := newEnv(t, sampleSchema, chain(60)...)
	if _, err := deep.evaluator().Expand(context.Background(), tuple.Object{Type: "folder", ID: "f59"}, "view"); !errors.Is(err, ErrMaxDepth) {
		t.Fatalf("got %v, want ErrMaxDepth", err)
	}
}

func TestUnavailableRevision(t *testing.T) {
	e := newEnv(t, sampleSchema, "document:d#owner@user:alice")
	got, err := New(e.schema, e.ds.At(e.head()+5), Options{}).Check(context.Background(), req("document:d#edit@user:alice"))
	if !errors.Is(err, datastore.ErrRevisionUnavailable) || got != Denied {
		t.Fatalf("got %v, %v", got, err)
	}
}
