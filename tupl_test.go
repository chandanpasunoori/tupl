package tupl_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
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

func newEngine(t *testing.T) (*tupl.Engine, context.Context) {
	t.Helper()
	ctx := context.Background()
	z := tupl.New(memory.New())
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
func mustToken(t *testing.T) func(tupl.Token, error) tupl.Token {
	return func(tok tupl.Token, err error) tupl.Token {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
}

func allowed(t *testing.T, z *tupl.Engine, c tupl.CheckRequest) bool {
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
		tupl.User("alice").As("editor").On("document", "readme"),
		tupl.Object("team", "eng").Rel("member").As("viewer").On("document", "readme"),
		tupl.User("bob").As("member").On("team", "eng"),
		tupl.Everyone("user").As("viewer").On("folder", "public"),
		tupl.Object("folder", "public").As("parent").On("document", "faq"),
	))
	for _, c := range []struct {
		req  tupl.CheckRequest
		want bool
	}{
		{tupl.User("alice").Can("edit").On("document", "readme"), true},
		{tupl.User("alice").Can("view").On("document", "readme"), true},
		{tupl.User("bob").Can("view").On("document", "readme"), true},
		{tupl.User("bob").Can("edit").On("document", "readme"), false},
		{tupl.User("anyone").Can("view").On("document", "faq"), true},
		{tupl.Object("team", "eng").Rel("member").Can("view").On("document", "readme"), true},
		{tupl.Object("service", "alice").Can("edit").On("document", "readme"), false},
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
	all, err := z.CheckAll(ctx, tupl.User("alice").Can("edit").On("document", "readme"), tupl.User("bob").Can("edit").On("document", "readme"))
	if err != nil || !all[0] || all[1] {
		t.Fatalf("CheckAll: %v, %v", all, err)
	}
	_, err = z.Check(ctx, tupl.Everyone("user").Can("view").On("document", "faq"))
	if !errors.Is(err, datastore.ErrInvalid) {
		t.Fatalf("checking a wildcard: %v", err)
	}
	mustToken(t)(z.Revoke(ctx, tupl.User("alice").As("editor").On("document", "readme")))
	if allowed(t, z, tupl.User("alice").Can("edit").On("document", "readme")) {
		t.Fatal("revoked access still granted")
	}
}

func TestNoSchema(t *testing.T) {
	z := tupl.New(memory.New())
	ctx := context.Background()
	if _, err := z.Check(ctx, tupl.User("a").Can("view").On("doc", "1")); !errors.Is(err, tupl.ErrNoSchema) {
		t.Fatalf("check: %v", err)
	}
	if _, err := z.Grant(ctx, tupl.User("a").As("viewer").On("doc", "1")); !errors.Is(err, tupl.ErrNoSchema) {
		t.Fatalf("grant: %v", err)
	}
}

// Every write is checked against the schema, with a clean error that names
// the relationship, and nothing of a rejected write is applied.
func TestWriteValidation(t *testing.T) {
	z, ctx := newEngine(t)
	ok := tupl.User("alice").As("owner").On("document", "d")
	cases := []struct {
		rel  tupl.Relationship
		want string
	}{
		{tupl.User("a").As("viewer").On("nope", "d"), `unknown type "nope"`},
		{tupl.User("a").As("nope").On("document", "d"), `"document" has no relation "nope"`},
		{tupl.User("a").As("view").On("document", "d"), "document#view is a permission; only relations can be written"},
		{tupl.Object("team", "t").As("owner").On("document", "d"), "relation document#owner doesn't allow subject type team (it allows user)"},
		{tupl.Everyone("user").As("viewer").On("document", "d"), "relation document#viewer doesn't allow the wildcard user:* (it allows user | team#member)"},
		{tupl.Object("team", "t").Rel("admin").As("viewer").On("document", "d"), "doesn't allow the subject set team#admin"},
		{tupl.Object("team", "t").Rel("member").As("owner").On("document", "d"), "doesn't allow the subject set team#member"},
		{tupl.User("a b").As("viewer").On("document", "d"), "isn't allowed"},
		{tupl.User("a").As("viewer").On("document", "*"), "isn't allowed"},
		{tupl.User("a").As("Viewer").On("document", "d"), "not valid"},
	}
	for _, c := range cases {
		for name, op := range map[string]func(...tupl.Relationship) tupl.WriteOp{"touch": tupl.Touch, "create": tupl.Create} {
			_, err := z.Write(ctx, tupl.Touch(ok), op(c.rel))
			if !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), c.rel.String()) {
				t.Errorf("%s %s: got %v, want ErrInvalid naming it and %q", name, c.rel, err, c.want)
			}
		}
	}
	n := 0
	for _, err := range z.Read(ctx, tupl.Filter{All: true}) {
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
	owner := tupl.User("alice").As("owner").On("account", "acme")
	mustToken(t)(z.Grant(ctx, owner))
	sub := func(typ, rel string) tupl.Filter {
		f := tupl.Filter{ResourceType: "account", Subject: &datastore.SubjectFilter{Type: typ}}
		if rel != "" {
			f.Subject.Relation = new(rel)
		}
		return f
	}
	cases := []struct {
		op   tupl.WriteOp
		want string
	}{
		{tupl.Forbid(tupl.Match("account", "acme", "ownr")), `"account" has no relation "ownr"`},
		{tupl.Ensure(tupl.Match("account", "acme", "ownr")), `"account" has no relation "ownr"`},
		{tupl.Require(tupl.Match("acount", "acme", "owner")), `unknown type "acount"`},
		{tupl.EnsureNone(tupl.Match("document", "", "view")), "document#view is a permission"},
		{tupl.Forbid(tupl.Filter{Relation: "nope", Subject: &datastore.SubjectFilter{Type: "user"}}), `no type has a relation "nope"`},
		{tupl.Forbid(sub("usr", "")), `unknown subject type "usr"`},
		{tupl.Forbid(sub("team", "membr")), `subject type "team" has no relation or permission "membr"`},
		{tupl.Forbid(tupl.Filter{}), "empty filter"},
	}
	for _, c := range cases {
		for _, update := range []tupl.WriteOp{tupl.Delete(owner), tupl.Touch(tupl.User("bob").As("owner").On("account", "acme"))} {
			_, err := z.Write(ctx, update, c.op)
			if !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want ErrInvalid with %q", err, c.want)
			}
		}
		if _, err := z.Write(ctx, c.op); !errors.Is(err, datastore.ErrInvalid) {
			t.Errorf("condition-only write: got %v", err)
		}
	}
	if !allowed(t, z, tupl.User("alice").Can("owner").On("account", "acme")) || allowed(t, z, tupl.User("bob").Can("owner").On("account", "acme")) {
		t.Fatal("a write with an invalid condition was applied")
	}
	for _, f := range []tupl.Filter{tupl.Match("account", "acme", "owner"), {Relation: "owner", Subject: &datastore.SubjectFilter{Type: "user"}}, sub("team", "member"), sub("user", ""), {All: true}} {
		for _, op := range []tupl.WriteOp{tupl.Require(f), tupl.Forbid(f)} {
			if _, err := z.Write(ctx, op); errors.Is(err, datastore.ErrInvalid) || err != nil && !errors.Is(err, datastore.ErrPrecondition) {
				t.Errorf("valid filter %v: %v", f, err)
			}
		}
	}
	// Reads and deletes by filter aren't checked, so stranded relationships
	// stay reachable.
	for _, err := range z.Read(ctx, tupl.Match("account", "", "ownr")) {
		t.Fatalf("read: %v", err)
	}
	if _, err := z.DeleteMatching(ctx, datastore.DeleteRequest{Filter: tupl.Match("gone", "", "")}); err != nil {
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
	z := tupl.New(store)
	_, err := z.WriteSchema(ctx, docsSchema)
	must(t, err)
	mustToken(t)(z.Grant(ctx, tupl.User("alice").As("owner").On("document", "d")))
	broken := tupl.New(failingStore{store})
	c := tupl.User("alice").Can("edit").On("document", "d")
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
	mustToken(t)(z.Grant(ctx, tupl.User("alice").As("owner").On("document", "d")))
	all, err := z.CheckAll(ctx,
		tupl.User("alice").Can("edit").On("document", "d"),
		tupl.User("alice").Can("nope").On("document", "d"),
		tupl.User("bob").Can("edit").On("document", "d"),
	)
	if all != nil || !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("got %v, %v; want ErrInvalid for the bad request", all, err)
	}
}

func TestMoveIsOneWrite(t *testing.T) {
	z, ctx := newEngine(t)
	mustToken(t)(z.Grant(ctx,
		tupl.User("old").As("viewer").On("folder", "a"),
		tupl.User("new").As("viewer").On("folder", "b"),
		tupl.Object("folder", "a").As("parent").On("document", "d"),
	))
	_, err := z.Write(ctx,
		tupl.Delete(tupl.Object("folder", "a").As("parent").On("document", "d")),
		tupl.Touch(tupl.Object("folder", "b").As("parent").On("document", "d")),
	)
	must(t, err)
	if allowed(t, z, tupl.User("old").Can("view").On("document", "d")) || !allowed(t, z, tupl.User("new").Can("view").On("document", "d")) {
		t.Fatal("access must follow the new parent only")
	}
}

func TestKeepAnOwner(t *testing.T) {
	z, ctx := newEngine(t)
	owner := func(id string) tupl.Relationship { return tupl.User(id).As("owner").On("account", "1") }
	mustToken(t)(z.Grant(ctx, owner("alice"), owner("bob")))
	keep := tupl.Ensure(tupl.Match("account", "1", "owner"))
	if _, err := z.Write(ctx, tupl.Delete(owner("alice")), keep); err != nil {
		t.Fatal(err)
	}
	_, err := z.Write(ctx, tupl.Delete(owner("bob")), keep)
	if !errors.Is(err, datastore.ErrPrecondition) {
		t.Fatalf("removing the last owner: %v", err)
	}
	if !allowed(t, z, tupl.User("bob").Can("owner").On("account", "1")) {
		t.Fatal("the last owner was removed")
	}
	_, err = z.Write(ctx, tupl.Create(owner("bob")))
	if !errors.Is(err, datastore.ErrAlreadyExists) {
		t.Fatalf("create of an existing owner: %v", err)
	}
	_, err = z.Write(ctx, tupl.Require(tupl.Match("account", "2", "")), tupl.Touch(owner("carol")))
	if !errors.Is(err, datastore.ErrPrecondition) {
		t.Fatalf("require: %v", err)
	}
	_, err = z.Write(ctx, tupl.Forbid(tupl.Match("account", "1", "owner")), tupl.Touch(owner("carol")))
	if !errors.Is(err, datastore.ErrPrecondition) {
		t.Fatalf("forbid: %v", err)
	}
	_, err = z.Write(ctx, tupl.EnsureNone(tupl.Match("account", "1", "owner")), tupl.Touch(owner("carol")))
	if !errors.Is(err, datastore.ErrPrecondition) {
		t.Fatalf("ensure none: %v", err)
	}
}

const orphanBase = `use expiration

caveat on_net(user_ip ipaddress, cidr string) {
	user_ip.in_cidr(cidr)
}

definition user {}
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
	relation reader: user | user with on_net | user with expiration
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
	readers := []string{`doc:1#reader@user:a`, `doc:1#reader@user:b[on_net:{"cidr":"10.0.0.0/8"}]`, `doc:1#reader@user:c[expiration:2099-01-01T00:00:00Z]`}
	cases := []struct {
		name    string
		next    string
		stored  []string
		reasons []string // one orphan group each, with every stored tuple in it
		denied  string   // a check the orphans must no longer grant
		// stranded, when set, is every relationship the groups hold, and
		// none other: the stored ones of other forms stay allowed.
		stranded []string
	}{
		{"removed type as resource", edit("definition gone {\n\trelation x: user\n}\n", ""),
			[]string{"gone:1#x@user:a"}, []string{`type "gone" removed`}, "", nil},
		{"removed type as subject", edit("definition service {}\n", "", "relation editor: user | service", "relation editor: user"),
			[]string{"doc:1#editor@service:s"}, []string{"doc#editor no longer allows service", `type "service" removed but used as a subject`}, "", nil},
		{"removed relation", edit("\trelation banned: user\n", "", "viewer - banned", "viewer"),
			[]string{"doc:1#banned@user:a"}, []string{"relation doc#banned removed"}, "", nil},
		{"relation became a permission", edit("\trelation banned: user\n", "\tpermission banned = editor\n"),
			[]string{"doc:1#banned@user:a"}, []string{"relation doc#banned is now a permission"}, "", nil},
		{"removed member used as a subject set", edit("\tpermission manage = admin\n", "", " | team#manage", ""),
			[]string{"doc:1#viewer@team:t#manage", "team:t#admin@user:a"}, []string{"doc#viewer no longer allows team#manage", "team#manage removed but used as a subject set"}, "doc:1#view@user:a", nil},
		{"plain type removed", edit("relation viewer: user | user:*", "relation viewer: user:*"),
			[]string{"doc:1#viewer@user:a"}, []string{"doc#viewer no longer allows user"}, "doc:1#view@user:a", nil},
		{"plain type removed, only the wildcard stored", edit("relation viewer: user | user:*", "relation viewer: user:*"),
			[]string{"doc:1#viewer@user:*"}, nil, "", nil},
		{"wildcard removed", edit("relation viewer: user | user:*", "relation viewer: user"),
			[]string{"doc:1#viewer@user:*"}, []string{"doc#viewer no longer allows user:*"}, "doc:1#view@user:a", nil},
		{"wildcard removed, only plain users stored", edit("relation viewer: user | user:*", "relation viewer: user"),
			[]string{"doc:1#viewer@user:a"}, nil, "", nil},
		{"subject set changed", edit("team#member | team#manage", "team#admin | team#manage"),
			[]string{"doc:1#viewer@team:t#member", "team:t#member@user:a"}, []string{"doc#viewer no longer allows team#member"}, "doc:1#view@user:a", nil},
		{"harmless change", edit("relation editor: user | service", "relation editor: user | service | team#member"),
			[]string{"doc:1#editor@service:s", "gone:1#x@user:a"}, nil, "", nil},
		// One form of a subject removed, others kept: only that form is
		// stranded, and the filter, broader, isn't one to delete with.
		{"caveated form removed", edit("relation reader: user | user with on_net | user with expiration", "relation reader: user | user with expiration"),
			readers, []string{"doc#reader no longer allows user with on_net"}, "", []string{readers[1]}},
		{"caveated form removed, only plain ones stored", edit("relation reader: user | user with on_net | user with expiration", "relation reader: user | user with expiration"),
			readers[:1], nil, "", nil},
		{"expiring form removed", edit("relation reader: user | user with on_net | user with expiration", "relation reader: user | user with on_net"),
			readers, []string{"doc#reader no longer allows user with expiration"}, "", []string{readers[2]}},
		{"plain form removed", edit("relation reader: user | user with on_net | user with expiration", "relation reader: user with on_net | user with expiration"),
			readers, []string{"doc#reader no longer allows user"}, "", []string{readers[0]}},
		{"every form removed", edit("relation reader: user | user with on_net | user with expiration", "relation reader: team#member"),
			readers, []string{"doc#reader no longer allows user, user with on_net, user with expiration"}, "", readers},
		// A caveat's parameters changed: what was stored with it that the
		// new ones don't fit is stranded; a stored context that still fits,
		// or none, isn't.
		{"caveat parameters changed", edit("caveat on_net(user_ip ipaddress, cidr string) {\n\tuser_ip.in_cidr(cidr)",
			"caveat on_net(user_ip ipaddress, cidrs list<string>) {\n\tcidrs.exists(c, user_ip.in_cidr(c))"),
			append(slices.Clone(readers), `doc:2#reader@user:d[on_net]`, `doc:3#reader@user:e[on_net:{"user_ip":"10.0.0.1"}]`),
			[]string{"caveat on_net changed, and stored contexts of doc#reader's user with on_net no longer fit it"}, "", []string{readers[1]}},
		{"caveat expression changed", edit("user_ip.in_cidr(cidr)", "!user_ip.in_cidr(cidr)"), readers, nil, "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setup := func() (*tupl.Engine, context.Context, tupl.Revision) {
				ctx := context.Background()
				z := tupl.New(memory.New())
				_, err := z.WriteSchema(ctx, orphanBase)
				must(t, err)
				for _, r := range c.stored {
					mustToken(t)(z.Grant(ctx, tuple.MustParse(r)))
				}
				_, rev, err := z.Schema(ctx)
				must(t, err)
				if c.denied != "" {
					r := tuple.MustParse(c.denied)
					if ok, err := z.Check(ctx, tupl.CheckRequest{Resource: r.Resource, Permission: r.Relation, Subject: r.Subject}); err != nil || !ok {
						t.Fatalf("%s should be allowed before the change: %v, %v", c.denied, ok, err)
					}
				}
				return z, ctx, rev
			}
			checkGroups := func(groups []tupl.Orphans) {
				t.Helper()
				var got, held []string
				for _, g := range groups {
					for _, r := range g.Sample {
						held = append(held, r.Full())
					}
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
				if c.stranded != nil {
					slices.Sort(held)
					if want := slices.Sorted(slices.Values(c.stranded)); !slices.Equal(held, want) {
						t.Fatalf("stranded %q, want %q", held, want)
					}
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
			var oe *tupl.OrphanError
			if !errors.As(err, &oe) || !errors.Is(err, tupl.ErrOrphans) {
				t.Fatalf("got %v, want an *OrphanError", err)
			}
			checkGroups(oe.Orphans)
			if _, rev, _ := z.Schema(ctx); rev != before {
				t.Fatal("a refused schema write changed the schema")
			}

			res, err = z.WriteSchema(ctx, c.next, tupl.DryRun())
			must(t, err)
			checkGroups(res.Orphans)
			if _, rev, _ := z.Schema(ctx); rev != before || res.Revision != 0 {
				t.Fatal("a dry run wrote the schema")
			}

			res, err = z.WriteSchema(ctx, c.next, tupl.Force())
			must(t, err)
			checkGroups(res.Orphans)
			if _, rev, _ := z.Schema(ctx); rev != res.Revision || rev <= before {
				t.Fatal("a forced write didn't write the schema")
			}
			n := 0
			for _, err := range z.Read(ctx, tupl.Filter{All: true}) {
				must(t, err)
				n++
			}
			if n != len(c.stored) {
				t.Fatalf("%d relationships stored after a forced write, want %d", n, len(c.stored))
			}
			if c.denied != "" {
				r := tuple.MustParse(c.denied)
				ok, err := z.Check(ctx, tupl.CheckRequest{Resource: r.Resource, Permission: r.Relation, Subject: r.Subject})
				if err != nil || ok {
					t.Fatalf("%s: %v, %v; orphans must grant nothing", c.denied, ok, err)
				}
			}
		})
	}
}

func TestSchemaWarningsAndErrors(t *testing.T) {
	z := tupl.New(memory.New())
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
	z := tupl.New(hs)
	_, err := z.WriteSchema(ctx, docsSchema)
	must(t, err)
	noBanned := strings.Replace(strings.Replace(docsSchema, "\trelation banned: user\n", "", 1), ") - banned", ")", 1)
	hs.runs = 1
	hs.hook = func() {
		if _, err := tupl.New(hs.Store).WriteSchema(ctx, noBanned); err != nil {
			t.Error(err)
		}
	}
	_, err = z.Grant(ctx, tupl.User("dan").As("banned").On("document", "d"))
	if !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), `"document" has no relation "banned"`) {
		t.Fatalf("got %v, want the write rejected under the new schema", err)
	}
	for r, err := range z.Read(ctx, tupl.Filter{All: true}) {
		t.Fatalf("orphan written: %v %v", r, err)
	}
}

// The retry after a schema change happens once; a second change in between
// goes to the caller.
func TestWriteRetriesOnce(t *testing.T) {
	ctx := context.Background()
	hs := &hookStore{Store: memory.New()}
	z := tupl.New(hs)
	_, err := z.WriteSchema(ctx, docsSchema)
	must(t, err)
	n := 0
	hs.hook = func() {
		n++
		if _, err := tupl.New(hs.Store).WriteSchema(ctx, docsSchema+fmt.Sprintf("\ndefinition extra%d {}\n", n)); err != nil {
			t.Error(err)
		}
	}
	hs.runs = 1
	mustToken(t)(z.Grant(ctx, tupl.User("a").As("owner").On("document", "d")))
	hs.runs = 2
	_, err = z.Grant(ctx, tupl.User("b").As("owner").On("document", "d"))
	if !errors.Is(err, datastore.ErrSchemaChanged) {
		t.Fatalf("got %v, want ErrSchemaChanged after two schema changes", err)
	}
}

func TestExplainAndExpand(t *testing.T) {
	z, ctx := newEngine(t)
	mustToken(t)(z.Grant(ctx, tupl.User("alice").As("owner").On("document", "d")))
	ok, exp, err := z.Explain(ctx, tupl.User("alice").Can("edit").On("document", "d"))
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
	got := tupl.DiffSchemas(prev, next)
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
	if d := tupl.DiffSchemas(nil, prev); len(d) != 3 || d[0] != "definition user added" {
		t.Fatalf("from nothing: %q", d)
	}
	if d := tupl.DiffSchemas(prev, prev); len(d) != 0 {
		t.Fatalf("no change: %q", d)
	}
}
