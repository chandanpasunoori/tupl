package zbar_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore"
	"github.com/chandanpasunoori/zbar/datastore/memory"
	"github.com/chandanpasunoori/zbar/schema"
	"github.com/chandanpasunoori/zbar/tuple"
)

const docsSchema = `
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

definition account {
	relation owner: user
}
`

func newEngine(t *testing.T) (*zbar.Engine, context.Context) {
	t.Helper()
	ctx := context.Background()
	z := zbar.New(memory.New())
	if _, err := z.WriteSchema(ctx, docsSchema); err != nil {
		t.Fatal(err)
	}
	return z, ctx
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// mustToken fails the test on a write's error: mustToken(t)(z.Grant(...)).
func mustToken(t *testing.T) func(zbar.Token, error) zbar.Token {
	return func(tok zbar.Token, err error) zbar.Token {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
}

func allowed(t *testing.T, z *zbar.Engine, c zbar.CheckRequest) bool {
	t.Helper()
	ok, err := z.Check(context.Background(), c)
	if err != nil {
		t.Fatalf("%s: %v", c, err)
	}
	return ok
}

func TestQuickStart(t *testing.T) {
	z, ctx := newEngine(t)
	mustToken(t)(z.Grant(ctx,
		zbar.User("alice").As("editor").On("document", "readme"),
		zbar.Object("team", "eng").Rel("member").As("viewer").On("document", "readme"),
		zbar.User("bob").As("member").On("team", "eng"),
		zbar.Everyone("user").As("viewer").On("folder", "public"),
		zbar.Object("folder", "public").As("parent").On("document", "faq"),
	))
	for _, c := range []struct {
		req  zbar.CheckRequest
		want bool
	}{
		{zbar.User("alice").Can("edit").On("document", "readme"), true},
		{zbar.User("alice").Can("view").On("document", "readme"), true},
		{zbar.User("bob").Can("view").On("document", "readme"), true},
		{zbar.User("bob").Can("edit").On("document", "readme"), false},
		{zbar.User("anyone").Can("view").On("document", "faq"), true},
		{zbar.Object("team", "eng").Rel("member").Can("view").On("document", "readme"), true},
		{zbar.Object("service", "alice").Can("edit").On("document", "readme"), false},
	} {
		ok, err := z.Check(ctx, c.req)
		if c.req.Subject.Type == "service" {
			if !errors.Is(err, datastore.ErrInvalid) || ok {
				t.Errorf("%s: %v, %v; want ErrInvalid for an unknown subject type", c.req, ok, err)
			}
			continue
		}
		if err != nil || ok != c.want {
			t.Errorf("%s: %v, %v; want %v", c.req, ok, err, c.want)
		}
	}
	all, err := z.CheckAll(ctx, zbar.User("alice").Can("edit").On("document", "readme"), zbar.User("bob").Can("edit").On("document", "readme"))
	if err != nil || !all[0] || all[1] {
		t.Fatalf("CheckAll: %v, %v", all, err)
	}
	_, err = z.Check(ctx, zbar.Everyone("user").Can("view").On("document", "faq"))
	if !errors.Is(err, datastore.ErrInvalid) {
		t.Fatalf("checking a wildcard: %v", err)
	}
	mustToken(t)(z.Revoke(ctx, zbar.User("alice").As("editor").On("document", "readme")))
	if allowed(t, z, zbar.User("alice").Can("edit").On("document", "readme")) {
		t.Fatal("revoked access still granted")
	}
}

func TestNoSchema(t *testing.T) {
	z := zbar.New(memory.New())
	ctx := context.Background()
	if _, err := z.Check(ctx, zbar.User("a").Can("view").On("doc", "1")); !errors.Is(err, zbar.ErrNoSchema) {
		t.Fatalf("check: %v", err)
	}
	if _, err := z.Grant(ctx, zbar.User("a").As("viewer").On("doc", "1")); !errors.Is(err, zbar.ErrNoSchema) {
		t.Fatalf("grant: %v", err)
	}
}

// Every write is checked against the schema, with a clean error that names
// the relationship, and nothing of a rejected write is applied.
func TestWriteValidation(t *testing.T) {
	z, ctx := newEngine(t)
	ok := zbar.User("alice").As("owner").On("document", "d")
	cases := []struct {
		rel  zbar.Relationship
		want string
	}{
		{zbar.User("a").As("viewer").On("nope", "d"), `unknown type "nope"`},
		{zbar.User("a").As("nope").On("document", "d"), `"document" has no relation "nope"`},
		{zbar.User("a").As("view").On("document", "d"), "document#view is a permission; only relations can be written"},
		{zbar.Object("team", "t").As("owner").On("document", "d"), "relation document#owner doesn't allow subject type team (it allows user)"},
		{zbar.Everyone("user").As("viewer").On("document", "d"), "relation document#viewer doesn't allow the wildcard user:* (it allows user | team#member)"},
		{zbar.Object("team", "t").Rel("admin").As("viewer").On("document", "d"), "doesn't allow the subject set team#admin"},
		{zbar.Object("team", "t").Rel("member").As("owner").On("document", "d"), "doesn't allow the subject set team#member"},
		{zbar.User("a b").As("viewer").On("document", "d"), "isn't allowed"},
		{zbar.User("a").As("viewer").On("document", "*"), "isn't allowed"},
		{zbar.User("a").As("Viewer").On("document", "d"), "not valid"},
	}
	for _, c := range cases {
		for name, op := range map[string]func(...zbar.Relationship) zbar.WriteOp{"touch": zbar.Touch, "create": zbar.Create} {
			_, err := z.Write(ctx, zbar.Touch(ok), op(c.rel))
			if !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), c.rel.String()) {
				t.Errorf("%s %s: got %v, want ErrInvalid naming it and %q", name, c.rel, err, c.want)
			}
		}
	}
	n := 0
	for _, err := range z.Read(ctx, zbar.Filter{All: true}) {
		must(t, err)
		n++
	}
	if n != 0 {
		t.Fatalf("%d relationships written by rejected writes", n)
	}
}

// A misspelled condition is an error, not a condition that never matches.
func TestConditionsAreValidated(t *testing.T) {
	z, ctx := newEngine(t)
	owner := zbar.User("alice").As("owner").On("account", "acme")
	mustToken(t)(z.Grant(ctx, owner))
	sub := func(typ, rel string) zbar.Filter {
		f := zbar.Filter{ResourceType: "account", Subject: &datastore.SubjectFilter{Type: typ}}
		if rel != "" {
			f.Subject.Relation = new(rel)
		}
		return f
	}
	cases := []struct {
		op   zbar.WriteOp
		want string
	}{
		{zbar.Forbid(zbar.Match("account", "acme", "ownr")), `"account" has no relation "ownr"`},
		{zbar.Ensure(zbar.Match("account", "acme", "ownr")), `"account" has no relation "ownr"`},
		{zbar.Require(zbar.Match("acount", "acme", "owner")), `unknown type "acount"`},
		{zbar.EnsureNone(zbar.Match("document", "", "view")), "document#view is a permission"},
		{zbar.Forbid(zbar.Filter{Relation: "nope", Subject: &datastore.SubjectFilter{Type: "user"}}), `no type has a relation "nope"`},
		{zbar.Forbid(sub("usr", "")), `unknown subject type "usr"`},
		{zbar.Forbid(sub("team", "membr")), `subject type "team" has no relation or permission "membr"`},
		{zbar.Forbid(zbar.Filter{}), "empty filter"},
	}
	for _, c := range cases {
		for _, update := range []zbar.WriteOp{zbar.Delete(owner), zbar.Touch(zbar.User("bob").As("owner").On("account", "acme"))} {
			_, err := z.Write(ctx, update, c.op)
			if !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want ErrInvalid with %q", err, c.want)
			}
		}
		if _, err := z.Write(ctx, c.op); !errors.Is(err, datastore.ErrInvalid) {
			t.Errorf("condition-only write: got %v", err)
		}
	}
	if !allowed(t, z, zbar.User("alice").Can("owner").On("account", "acme")) || allowed(t, z, zbar.User("bob").Can("owner").On("account", "acme")) {
		t.Fatal("a write with an invalid condition was applied")
	}
	for _, f := range []zbar.Filter{zbar.Match("account", "acme", "owner"), {Relation: "owner", Subject: &datastore.SubjectFilter{Type: "user"}}, sub("team", "member"), sub("user", ""), {All: true}} {
		for _, op := range []zbar.WriteOp{zbar.Require(f), zbar.Forbid(f)} {
			if _, err := z.Write(ctx, op); errors.Is(err, datastore.ErrInvalid) || err != nil && !errors.Is(err, datastore.ErrPrecondition) {
				t.Errorf("valid filter %v: %v", f, err)
			}
		}
	}
	// Reads and deletes by filter aren't checked, so stranded relationships
	// stay reachable.
	for _, err := range z.Read(ctx, zbar.Match("account", "", "ownr")) {
		t.Fatalf("read: %v", err)
	}
	if _, err := z.DeleteMatching(ctx, datastore.DeleteRequest{Filter: zbar.Match("gone", "", "")}); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

// failingStore answers schema reads but fails every relationship query.
type failingStore struct{ *memory.Store }

func (f failingStore) At(rev datastore.Revision) datastore.Reader {
	return failingReader{f.Store.At(rev)}
}

type failingReader struct{ datastore.Reader }

var errDisk = errors.New("disk on fire")

func (failingReader) Query(context.Context, datastore.Filter, datastore.Page) iter.Seq2[tuple.Relationship, error] {
	return func(yield func(tuple.Relationship, error) bool) { yield(tuple.Relationship{}, errDisk) }
}

func TestFailClosed(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	z := zbar.New(store)
	_, err := z.WriteSchema(ctx, docsSchema)
	must(t, err)
	mustToken(t)(z.Grant(ctx, zbar.User("alice").As("owner").On("document", "d")))
	broken := zbar.New(failingStore{store})
	c := zbar.User("alice").Can("edit").On("document", "d")
	if ok, err := broken.Check(ctx, c); ok || !errors.Is(err, errDisk) {
		t.Errorf("Check: %v, %v", ok, err)
	}
	if ok, exp, err := broken.Explain(ctx, c); ok || exp != nil || !errors.Is(err, errDisk) {
		t.Errorf("Explain: %v, %v, %v", ok, exp, err)
	}
	if all, err := broken.CheckAll(ctx, c, c); all != nil || !errors.Is(err, errDisk) {
		t.Errorf("CheckAll: %v, %v", all, err)
	}
	if ok, err := z.Check(ctx, c); !ok || err != nil {
		t.Fatalf("the healthy engine must allow it: %v %v", ok, err)
	}
}

func TestCheckAllFailsOnAnyError(t *testing.T) {
	z, ctx := newEngine(t)
	mustToken(t)(z.Grant(ctx, zbar.User("alice").As("owner").On("document", "d")))
	all, err := z.CheckAll(ctx,
		zbar.User("alice").Can("edit").On("document", "d"),
		zbar.User("alice").Can("nope").On("document", "d"),
		zbar.User("bob").Can("edit").On("document", "d"),
	)
	if all != nil || !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("got %v, %v; want ErrInvalid for the bad request", all, err)
	}
}

func TestMoveIsOneWrite(t *testing.T) {
	z, ctx := newEngine(t)
	mustToken(t)(z.Grant(ctx,
		zbar.User("old").As("viewer").On("folder", "a"),
		zbar.User("new").As("viewer").On("folder", "b"),
		zbar.Object("folder", "a").As("parent").On("document", "d"),
	))
	_, err := z.Write(ctx,
		zbar.Delete(zbar.Object("folder", "a").As("parent").On("document", "d")),
		zbar.Touch(zbar.Object("folder", "b").As("parent").On("document", "d")),
	)
	must(t, err)
	if allowed(t, z, zbar.User("old").Can("view").On("document", "d")) || !allowed(t, z, zbar.User("new").Can("view").On("document", "d")) {
		t.Fatal("access must follow the new parent only")
	}
}

func TestKeepAnOwner(t *testing.T) {
	z, ctx := newEngine(t)
	owner := func(id string) zbar.Relationship { return zbar.User(id).As("owner").On("account", "1") }
	mustToken(t)(z.Grant(ctx, owner("alice"), owner("bob")))
	keep := zbar.Ensure(zbar.Match("account", "1", "owner"))
	if _, err := z.Write(ctx, zbar.Delete(owner("alice")), keep); err != nil {
		t.Fatal(err)
	}
	_, err := z.Write(ctx, zbar.Delete(owner("bob")), keep)
	if !errors.Is(err, datastore.ErrPrecondition) {
		t.Fatalf("removing the last owner: %v", err)
	}
	if !allowed(t, z, zbar.User("bob").Can("owner").On("account", "1")) {
		t.Fatal("the last owner was removed")
	}
	_, err = z.Write(ctx, zbar.Create(owner("bob")))
	if !errors.Is(err, datastore.ErrAlreadyExists) {
		t.Fatalf("create of an existing owner: %v", err)
	}
	_, err = z.Write(ctx, zbar.Require(zbar.Match("account", "2", "")), zbar.Touch(owner("carol")))
	if !errors.Is(err, datastore.ErrPrecondition) {
		t.Fatalf("require: %v", err)
	}
	_, err = z.Write(ctx, zbar.Forbid(zbar.Match("account", "1", "owner")), zbar.Touch(owner("carol")))
	if !errors.Is(err, datastore.ErrPrecondition) {
		t.Fatalf("forbid: %v", err)
	}
	_, err = z.Write(ctx, zbar.EnsureNone(zbar.Match("account", "1", "owner")), zbar.Touch(owner("carol")))
	if !errors.Is(err, datastore.ErrPrecondition) {
		t.Fatalf("ensure none: %v", err)
	}
}

const orphanBase = `definition user {}
definition service {}
definition team {
	relation member: user
	relation admin: user
	permission manage = admin
}
definition doc {
	relation viewer: user | user:* | team#member | team#manage
	relation banned: user
	relation editor: user | service
	permission view = viewer - banned
}
definition gone {
	relation x: user
}
`

func TestSchemaOrphans(t *testing.T) {
	edit := func(pairs ...string) string {
		out := orphanBase
		for i := 0; i < len(pairs); i += 2 {
			if !strings.Contains(out, pairs[i]) {
				panic(pairs[i])
			}
			out = strings.Replace(out, pairs[i], pairs[i+1], 1)
		}
		return out
	}
	cases := []struct {
		name    string
		next    string
		stored  []string
		reasons []string // one orphan group each, with every stored tuple in it
		denied  string   // a check the orphans must no longer grant
	}{
		{"removed type as resource", edit("definition gone {\n\trelation x: user\n}\n", ""),
			[]string{"gone:1#x@user:a"}, []string{`type "gone" removed`}, ""},
		{"removed type as subject", edit("definition service {}\n", "", "relation editor: user | service", "relation editor: user"),
			[]string{"doc:1#editor@service:s"}, []string{"doc#editor no longer allows service", `type "service" removed but used as a subject`}, ""},
		{"removed relation", edit("\trelation banned: user\n", "", "viewer - banned", "viewer"),
			[]string{"doc:1#banned@user:a"}, []string{"relation doc#banned removed"}, ""},
		{"relation became a permission", edit("\trelation banned: user\n", "\tpermission banned = editor\n"),
			[]string{"doc:1#banned@user:a"}, []string{"relation doc#banned is now a permission"}, ""},
		{"removed member used as a subject set", edit("\tpermission manage = admin\n", "", " | team#manage", ""),
			[]string{"doc:1#viewer@team:t#manage", "team:t#admin@user:a"}, []string{"doc#viewer no longer allows team#manage", "team#manage removed but used as a subject set"}, "doc:1#view@user:a"},
		{"plain type removed", edit("relation viewer: user | user:*", "relation viewer: user:*"),
			[]string{"doc:1#viewer@user:a"}, []string{"doc#viewer no longer allows user"}, "doc:1#view@user:a"},
		{"plain type removed, only the wildcard stored", edit("relation viewer: user | user:*", "relation viewer: user:*"),
			[]string{"doc:1#viewer@user:*"}, nil, ""},
		{"wildcard removed", edit("relation viewer: user | user:*", "relation viewer: user"),
			[]string{"doc:1#viewer@user:*"}, []string{"doc#viewer no longer allows user:*"}, "doc:1#view@user:a"},
		{"wildcard removed, only plain users stored", edit("relation viewer: user | user:*", "relation viewer: user"),
			[]string{"doc:1#viewer@user:a"}, nil, ""},
		{"subject set changed", edit("team#member | team#manage", "team#admin | team#manage"),
			[]string{"doc:1#viewer@team:t#member", "team:t#member@user:a"}, []string{"doc#viewer no longer allows team#member"}, "doc:1#view@user:a"},
		{"harmless change", edit("relation editor: user | service", "relation editor: user | service | team#member"),
			[]string{"doc:1#editor@service:s", "gone:1#x@user:a"}, nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setup := func() (*zbar.Engine, context.Context, zbar.Revision) {
				ctx := context.Background()
				z := zbar.New(memory.New())
				_, err := z.WriteSchema(ctx, orphanBase)
				must(t, err)
				for _, r := range c.stored {
					mustToken(t)(z.Grant(ctx, tuple.MustParse(r)))
				}
				_, rev, err := z.Schema(ctx)
				must(t, err)
				if c.denied != "" {
					r := tuple.MustParse(c.denied)
					if ok, err := z.Check(ctx, zbar.CheckRequest{Resource: r.Resource, Permission: r.Relation, Subject: r.Subject}); err != nil || !ok {
						t.Fatalf("%s should be allowed before the change: %v, %v", c.denied, ok, err)
					}
				}
				return z, ctx, rev
			}
			checkGroups := func(groups []zbar.Orphans) {
				t.Helper()
				var got []string
				for _, g := range groups {
					got = append(got, g.Reason)
					if g.Count != len(g.Sample) || g.Count == 0 {
						t.Errorf("%s: count %d, sample %v", g.Reason, g.Count, g.Sample)
					}
					for _, r := range g.Sample {
						if !g.Filter.Matches(r) {
							t.Errorf("%s: sample %s doesn't match the group's filter", g.Reason, r)
						}
					}
				}
				slices.Sort(got)
				want := slices.Sorted(slices.Values(c.reasons))
				if !slices.Equal(got, want) {
					t.Fatalf("orphan groups %q, want %q", got, want)
				}
			}

			z, ctx, before := setup()
			res, err := z.WriteSchema(ctx, c.next)
			if c.reasons == nil {
				must(t, err)
				if len(res.Orphans) != 0 || res.Revision <= before {
					t.Fatalf("%+v", res)
				}
				return
			}
			var oe *zbar.OrphanError
			if !errors.As(err, &oe) || !errors.Is(err, zbar.ErrOrphans) {
				t.Fatalf("got %v, want an *OrphanError", err)
			}
			checkGroups(oe.Orphans)
			if _, rev, _ := z.Schema(ctx); rev != before {
				t.Fatal("a refused schema write changed the schema")
			}

			res, err = z.WriteSchema(ctx, c.next, zbar.DryRun())
			must(t, err)
			checkGroups(res.Orphans)
			if _, rev, _ := z.Schema(ctx); rev != before || res.Revision != 0 {
				t.Fatal("a dry run wrote the schema")
			}

			res, err = z.WriteSchema(ctx, c.next, zbar.Force())
			must(t, err)
			checkGroups(res.Orphans)
			if _, rev, _ := z.Schema(ctx); rev != res.Revision || rev <= before {
				t.Fatal("a forced write didn't write the schema")
			}
			n := 0
			for _, err := range z.Read(ctx, zbar.Filter{All: true}) {
				must(t, err)
				n++
			}
			if n != len(c.stored) {
				t.Fatalf("%d relationships stored after a forced write, want %d", n, len(c.stored))
			}
			if c.denied != "" {
				r := tuple.MustParse(c.denied)
				ok, err := z.Check(ctx, zbar.CheckRequest{Resource: r.Resource, Permission: r.Relation, Subject: r.Subject})
				if err != nil || ok {
					t.Fatalf("%s: %v, %v; orphans must grant nothing", c.denied, ok, err)
				}
			}
		})
	}
}

func TestSchemaWarningsAndErrors(t *testing.T) {
	z := zbar.New(memory.New())
	ctx := context.Background()
	res, err := z.WriteSchema(ctx, "definition user {}\ndefinition doc {\n relation a: user\n relation b: user\n relation c: user\n permission p = a + b - c\n}")
	must(t, err)
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "mixes operators") {
		t.Fatalf("warnings: %v", res.Warnings)
	}
	_, err = z.WriteSchema(ctx, "definition doc { relation a: nope }")
	var es schema.Errors
	if !errors.Is(err, datastore.ErrInvalid) || !errors.As(err, &es) {
		t.Fatalf("type error: %v", err)
	}
}

// hookStore runs hook before relationship writes, while runs > 0.
type hookStore struct {
	*memory.Store
	mu   sync.Mutex
	runs int
	hook func()
}

func (h *hookStore) Write(ctx context.Context, req datastore.WriteRequest) (datastore.Revision, error) {
	h.mu.Lock()
	run := len(req.Updates) > 0 && h.runs > 0
	if run {
		h.runs--
	}
	h.mu.Unlock()
	if run {
		h.hook()
	}
	return h.Store.Write(ctx, req)
}

// A schema change that lands between validating a write and storing it makes
// the write validate again, so it can't create an orphan.
func TestWriteRevalidatesAfterSchemaChange(t *testing.T) {
	ctx := context.Background()
	hs := &hookStore{Store: memory.New()}
	z := zbar.New(hs)
	_, err := z.WriteSchema(ctx, docsSchema)
	must(t, err)
	noBanned := strings.Replace(strings.Replace(docsSchema, "\trelation banned: user\n", "", 1), ") - banned", ")", 1)
	hs.runs = 1
	hs.hook = func() {
		if _, err := zbar.New(hs.Store).WriteSchema(ctx, noBanned); err != nil {
			t.Error(err)
		}
	}
	_, err = z.Grant(ctx, zbar.User("dan").As("banned").On("document", "d"))
	if !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), `"document" has no relation "banned"`) {
		t.Fatalf("got %v, want the write rejected under the new schema", err)
	}
	for r, err := range z.Read(ctx, zbar.Filter{All: true}) {
		t.Fatalf("orphan written: %v %v", r, err)
	}
}

// The retry after a schema change happens once; a second change in between
// goes to the caller.
func TestWriteRetriesOnce(t *testing.T) {
	ctx := context.Background()
	hs := &hookStore{Store: memory.New()}
	z := zbar.New(hs)
	_, err := z.WriteSchema(ctx, docsSchema)
	must(t, err)
	n := 0
	hs.hook = func() {
		n++
		if _, err := zbar.New(hs.Store).WriteSchema(ctx, docsSchema+fmt.Sprintf("\ndefinition extra%d {}\n", n)); err != nil {
			t.Error(err)
		}
	}
	hs.runs = 1
	mustToken(t)(z.Grant(ctx, zbar.User("a").As("owner").On("document", "d")))
	hs.runs = 2
	_, err = z.Grant(ctx, zbar.User("b").As("owner").On("document", "d"))
	if !errors.Is(err, datastore.ErrSchemaChanged) {
		t.Fatalf("got %v, want ErrSchemaChanged after two schema changes", err)
	}
}

func TestExplainAndExpand(t *testing.T) {
	z, ctx := newEngine(t)
	mustToken(t)(z.Grant(ctx, zbar.User("alice").As("owner").On("document", "d")))
	ok, exp, err := z.Explain(ctx, zbar.User("alice").Can("edit").On("document", "d"))
	if err != nil || !ok || !strings.Contains(exp.String(), "document:d#owner@user:alice") {
		t.Fatalf("%v %v\n%v", ok, err, exp)
	}
	tree, err := z.Expand(ctx, "document", "d", "owner")
	if err != nil || len(tree.Subjects) != 1 || tree.Subjects[0] != (tuple.Subject{Type: "user", ID: "alice"}) {
		t.Fatalf("%v %v", tree, err)
	}
}

func TestDiffSchemas(t *testing.T) {
	prev, err := schema.Load("definition user {}\ndefinition team { relation member: user }\ndefinition doc {\n relation viewer: user\n relation banned: user\n permission view = viewer - banned\n}")
	must(t, err)
	next, err := schema.Load("definition user {}\ndefinition doc {\n relation viewer: user | user:*\n permission banned = viewer\n permission view = viewer\n relation owner: user\n}\ndefinition folder {}")
	must(t, err)
	got := zbar.DiffSchemas(prev, next)
	want := []string{
		"definition team removed",
		"relation viewer: user changed to relation viewer: user | user:*",
		"doc#banned changed from a relation to a permission",
		"permission view = viewer - banned changed to permission view = viewer",
		"relation doc#owner added",
		"definition folder added",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if d := zbar.DiffSchemas(nil, prev); len(d) != 3 || d[0] != "definition user added" {
		t.Fatalf("from nothing: %q", d)
	}
	if d := zbar.DiffSchemas(prev, prev); len(d) != 0 {
		t.Fatalf("no change: %q", d)
	}
}
