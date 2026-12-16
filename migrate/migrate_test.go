package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/client"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/internal/randgen"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/server"
	"github.com/chandanpasunoori/tupl/tuple"
)

const v1 = `definition user {}

definition group {
	relation member: user | group#member
}

definition folder {
	relation viewer: user | group#member
	relation parent: folder
	permission view = viewer + parent->view
}

definition document {
	relation parent: folder
	relation viewer: user | group#member
	relation editor: user
	relation approved: user
	relation banned: user
	relation public: user:*
	permission edit = editor & approved
	permission view = (viewer + edit + parent->view) - banned
}
`

// v2 drops edit from view, and makes public documents viewable.
var v2 = strings.Replace(v1, "permission view = (viewer + edit + parent->view) - banned", "permission view = (viewer + parent->view + public) - banned", 1)

var fixture = []string{
	"group:eng#member@user:carol",
	"group:eng#member@user:mallory",
	"folder:root#viewer@group:eng#member",
	"folder:q#parent@folder:root",
	"document:q3#parent@folder:q",
	"document:q3#banned@user:mallory",
	"document:d#editor@user:erin",
	"document:d#editor@user:fay",
	"document:d#approved@user:fay",
	"document:pub#public@user:*",
	"document:solo#viewer@user:dan",
}

// One record for each cause, an error, and agreements; line 9 is JSON, and
// line 11 names a relation, which the control must deny too.
const records = `document:q3#view@user:carol deny
document:q3#view@user:mallory allow
document:d#view@user:erin allow
document:solo#view@user:nobody allow
document:missing#view@user:carol allow
document:solo#view@user:carol allow
document:q3#nope@user:carol allow
document:solo#view@user:dan allow
{"resource": "document:d", "permission": "view", "subject": "user:fay", "allowed": true}
document:q3#view@user:dan deny
document:solo#viewer@user:dan allow
`

func rels(t *testing.T, ss []string) func(func(tuple.Relationship, error) bool) {
	t.Helper()
	var out []tuple.Relationship
	for _, s := range ss {
		out = append(out, tuple.MustParse(s))
	}
	return slicePairs(out)
}

func snapshot(t *testing.T, name, text string) *Source {
	t.Helper()
	s, err := Snapshot(context.Background(), name, text, rels(t, fixture))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func text(t *testing.T, r *Report) string {
	t.Helper()
	var b bytes.Buffer
	if err := r.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestReadRecords(t *testing.T) {
	var got []string
	for r, err := range ReadRecords(strings.NewReader(records)) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, r.Check.String()+" "+map[bool]string{true: "allow", false: "deny"}[r.Allowed])
	}
	if len(got) != 11 || got[8] != "document:d#view@user:fay allow" {
		t.Fatalf("records: %q", got)
	}
	// A context after the decision, or in the JSON form.
	for _, in := range []string{`document:d#view@user:a allow {"user_ip": "10.0.0.1", "n": 3}`,
		`{"resource": "document:d", "permission": "view", "subject": "user:a", "allowed": true, "context": {"user_ip": "10.0.0.1", "n": 3}}`} {
		for r, err := range ReadRecords(strings.NewReader(in)) {
			if err != nil || !r.Allowed || r.Check.Context["user_ip"] != "10.0.0.1" || fmt.Sprint(r.Check.Context["n"]) != "3" {
				t.Errorf("%s: %+v, %v", in, r, err)
			}
		}
	}
	for _, c := range []struct{ in, err string }{
		{"\n// a comment\ndocument:d#view@user:a maybe\n", "line 3: the decision is \"maybe\""},
		{"document:d#view@user:a\n", "line 1: want resource#permission@subject and allow or deny"},
		{"document:d#view@user:a allow extra\n", "line 1: after the decision, want a context: a JSON object"},
		{"document:d#view@user:a allow [1]\n", "line 1: after the decision, want a context: a JSON object"},
		{"document:d#view@user:a allow {\"a\": 1} {}\n", "line 1: after the decision, want a context: a JSON object"},
		{"document:d#view allow\n", "line 1: "},
		{"document:d#view@user:* allow\n", "line 1: document:d#view@user:*: the subject is a wildcard"},
		{`{"resource": "document:d", "permission": "view", "subject": "user:a"}` + "\n", `line 1: no "allowed"`},
		{`{"resource": "document:d", "permission": "view", "subject": "user:a", "allowed": true, "why": 1}` + "\n", "line 1: bad JSON"},
		{`{"resource": "document:d", "permission": "view", "subject": "user:a", "allowed": "yes"}` + "\n", "line 1: bad JSON"},
		{`{"resource": "document:d", "subject": "user:a", "allowed": true}` + "\n", `line 1: want "resource", "permission" and "subject"`},
		{"document:d#view@user:a allow\n" + strings.Repeat("x", maxLine+1) + "\n", "line 2: "},
	} {
		var err error
		n := 0
		for _, e := range ReadRecords(strings.NewReader(c.in)) {
			if e != nil {
				err = e
				break
			}
			n++
		}
		if err == nil || !strings.HasPrefix(err.Error(), c.err) {
			t.Errorf("%q: got %v after %d records, want an error starting %q", c.in, err, n, c.err)
		}
	}
}

func TestReplay(t *testing.T) {
	rep, err := Replay(context.Background(), snapshot(t, "fixture", v1), ReadRecords(strings.NewReader(records)), ReplayOptions{Name: "records.txt", Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	want := `replayed 11 records of records.txt against fixture: 4 agree, 6 differ, 1 errors
expirations judged at 2026-12-15T12:00:00Z
tupl allows, the records deny: 1
       1  document view  via document#parent@folder > folder#parent@folder > folder#viewer@group#member > group#member@user
          e.g. line 1: user:carol document:q3
tupl denies, the records allow: 5
       1  document view  excluded document#banned
          e.g. line 2: user:mallory document:q3
       1  document view  intersection document#approved
          e.g. line 3: user:erin document:d
       1  document view  no_grant
          e.g. line 6: user:carol document:solo
       1  document view  unknown_resource
          e.g. line 5: user:carol document:missing
       1  document view  unknown_subject
          e.g. line 4: user:nobody document:solo
tupl couldn't answer: 1
       1  document nope  not_in_schema
          e.g. line 7: user:carol document:q3
control, every permission stripped: 8 differences, as there must be 8
`
	if got := text(t, rep); got != want {
		t.Fatalf("report:\n%s\nwant:\n%s", got, want)
	}
	if rep.CrossCheck != nil {
		t.Fatal("a cross-check without a server")
	}
}

// A comparer that always agrees finds nothing, and the control says so.
func TestReplayControlCatchesABrokenComparer(t *testing.T) {
	defer func(f func(bool, error, bool) tupl.Outcome) { compareOutcome = f }(compareOutcome)
	compareOutcome = func(bool, error, bool) tupl.Outcome { return tupl.Agree }
	rep, err := Replay(context.Background(), snapshot(t, "fixture", v1), ReadRecords(strings.NewReader(records)), ReplayOptions{})
	if !errors.Is(err, ErrControl) || rep == nil || rep.Differ != 0 {
		t.Fatalf("got %v, with %+v", err, rep)
	}
	t.Log(err)
}

// With no allowed records, an empty tupl would agree with every one.
func TestReplayNeedsAnAllow(t *testing.T) {
	_, err := Replay(context.Background(), snapshot(t, "fixture", v1),
		ReadRecords(strings.NewReader("document:q3#view@user:dan deny\ndocument:q3#nope@user:dan allow\n")), ReplayOptions{})
	if !errors.Is(err, ErrControl) || !strings.Contains(err.Error(), "no record that tupl could check was allowed") {
		t.Fatalf("got %v", err)
	}
}

func TestReplayStopsAtABadLine(t *testing.T) {
	_, err := Replay(context.Background(), snapshot(t, "fixture", v1),
		ReadRecords(strings.NewReader("document:solo#view@user:dan allow\ndocument:solo#view@user:dan yes\n")), ReplayOptions{})
	if err == nil || !strings.HasPrefix(err.Error(), "line 2: ") {
		t.Fatalf("got %v", err)
	}
}

// A snapshot read from a server is cross-checked there. A snapshot that
// lost a relationship on the way disagrees with the server, and the replay
// fails rather than test what won't enforce.
func TestReplayCrossCheck(t *testing.T) {
	ctx := context.Background()
	srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	c := client.New(ts.URL, "")
	if _, err := c.WriteSchema(ctx, v1); err != nil {
		t.Fatal(err)
	}
	var all []tupl.Relationship
	for _, s := range fixture {
		all = append(all, tuple.MustParse(s))
	}
	if _, err := c.Grant(ctx, all...); err != nil {
		t.Fatal(err)
	}
	src, err := FromServer(ctx, "test", c)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Replay(ctx, src, ReadRecords(strings.NewReader(records)), ReplayOptions{CrossCheck: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if cc := rep.CrossCheck; cc == nil || cc.Sampled != 10 || cc.Agreed != 10 || cc.Revision != string(src.Token) || src.Token == "" {
		t.Fatalf("cross-check: %+v, token %q", rep.CrossCheck, src.Token)
	}
	if !strings.Contains(text(t, rep), "cross-check on the server at "+string(src.Token)+": 10 of 10 sampled records agree") {
		t.Fatalf("report:\n%s", text(t, rep))
	}

	lost := tuple.MustParse("document:solo#viewer@user:dan")
	if _, err := src.store.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Delete, Rel: lost}}}); err != nil {
		t.Fatal(err)
	}
	_, err = Replay(ctx, src, ReadRecords(strings.NewReader(records)), ReplayOptions{CrossCheck: 1000})
	if !errors.Is(err, ErrDisagree) || !strings.Contains(err.Error(), "line 8, document:solo#view@user:dan, is false in the snapshot and true on the server") {
		t.Fatalf("got %v", err)
	}
	t.Log(err)
}

func TestCompareSchemaChange(t *testing.T) {
	ctx := context.Background()
	a := snapshot(t, "v1", v1)
	b, err := a.WithSchema(ctx, "v2", v2)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Compare(ctx, a, b, CompareOptions{Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	want := `compared v1 (A) with v2 (B) over 9 subjects: A allows 8, B allows 13; 7 agree, 7 differ, 0 errors
expirations judged at 2026-12-15T12:00:00Z
B allows, A denies: 6
       5  document view  via document#public@user:*; denied: no_grant
          e.g. user:carol document:pub
          e.g. user:dan document:pub
          e.g. user:erin document:pub
       1  document view  via document#public@user:*; denied: unknown_subject
          e.g. user:tupl-unseen document:pub
A allows, B denies: 1
       1  document view  via (document#editor@user & document#approved@user); denied: no_grant
          e.g. user:fay document:d
control, every permission stripped: 8 differences, as there must be 8
`
	if got := text(t, rep); got != want {
		t.Fatalf("report:\n%s\nwant:\n%s", got, want)
	}
}

// The same schema, written differently, gives the same access.
func TestCompareSameSchema(t *testing.T) {
	ctx := context.Background()
	a := snapshot(t, "v1", v1)
	b, err := a.WithSchema(ctx, "v1 again", strings.ReplaceAll(v1, "\t", "    "))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Compare(ctx, a, b, CompareOptions{Now: testNow})
	if err != nil || rep.Differ != 0 || rep.Agree != 8 || len(rep.Groups) != 0 {
		t.Fatalf("got %v:\n%s", err, text(t, rep))
	}
}

// A listing is complete: what it doesn't list is denied.
func TestCompareListing(t *testing.T) {
	ctx := context.Background()
	a := snapshot(t, "v1", v1)
	listing := `folder:root#view@user:carol
folder:q#view@user:carol
document:q3#view@user:carol
folder:root#view@user:mallory
folder:q#view@user:mallory
document:d#edit@user:fay
document:d#view@user:fay
document:solo#view@user:dan
`
	same, err := FromListing("listing", strings.NewReader(listing))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Compare(ctx, a, same, CompareOptions{Now: testNow})
	if err != nil || rep.Differ != 0 || rep.Agree != 8 {
		t.Fatalf("got %v:\n%s", err, text(t, rep))
	}
	// One access missing, one too many.
	other := strings.Replace(listing, "document:solo#view@user:dan\n", "document:solo#view@user:erin\n", 1)
	b, err := FromListing("other", strings.NewReader(other))
	if err != nil {
		t.Fatal(err)
	}
	rep, err = Compare(ctx, a, b, CompareOptions{Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	want := `compared v1 (A) with other (B) over 9 subjects: A allows 8, B allows 8; 7 agree, 2 differ, 0 errors
expirations judged at 2026-12-15T12:00:00Z
B allows, A denies: 1
       1  document view  listed; denied: no_grant
          e.g. user:erin document:solo
A allows, B denies: 1
       1  document view  via document#viewer@user; denied: not listed
          e.g. user:dan document:solo
control, every permission stripped: 8 differences, as there must be 8
`
	if got := text(t, rep); got != want {
		t.Fatalf("report:\n%s\nwant:\n%s", got, want)
	}
}

// A control that strips nothing finds no differences, and fails.
func TestCompareControlCatchesABrokenStrip(t *testing.T) {
	defer func(f func(*Source, context.Context) (*Source, error)) { strip = f }(strip)
	strip = func(s *Source, _ context.Context) (*Source, error) { return s, nil }
	a := snapshot(t, "v1", v1)
	rep, err := Compare(context.Background(), a, a, CompareOptions{Now: testNow})
	if !errors.Is(err, ErrControl) || rep == nil || rep.Control.Found != 0 || rep.Control.Expected != 8 {
		t.Fatalf("got %v, with %+v", err, rep)
	}
	t.Log(err)
}

// The report is byte for byte the same whatever the number of workers, on
// random schemas with differences in both directions.
func TestCompareWorkers(t *testing.T) {
	ctx := context.Background()
	tried := 0
	for i := range 40 {
		seed := uint64(1000 + i)
		ca := randgen.New(rand.New(rand.NewPCG(seed, seed)))
		a, err := Snapshot(ctx, "a", ca.Text, slicePairs(ca.Rels))
		if err != nil {
			t.Fatal(err)
		}
		// B drops a third of A's relationships, so the two differ.
		var some []tuple.Relationship
		for j, r := range ca.Rels {
			if j%3 != 0 {
				some = append(some, r)
			}
		}
		b, err := Snapshot(ctx, "b", ca.Text, slicePairs(some))
		if err != nil {
			t.Fatal(err)
		}
		var reports []string
		for _, n := range []int{1, 8} {
			rep, err := Compare(ctx, a, b, CompareOptions{Workers: n, Examples: 1000, Now: testNow})
			if errors.Is(err, ErrControl) && rep.AllowedA == 0 {
				break
			}
			if err != nil {
				t.Fatalf("seed %d, %d workers: %v", seed, n, err)
			}
			var j bytes.Buffer
			if err := rep.WriteJSON(&j); err != nil {
				t.Fatal(err)
			}
			reports = append(reports, text(t, rep)+j.String())
		}
		if len(reports) < 2 {
			continue
		}
		tried++
		if reports[0] != reports[1] {
			t.Fatalf("seed %d: 1 worker and 8 workers differ:\n%s\n---\n%s", seed, reports[0], reports[1])
		}
	}
	if tried < 25 {
		t.Fatalf("only %d cases compared", tried)
	}
}

func TestCompareNeedsAccess(t *testing.T) {
	ctx := context.Background()
	empty, err := Snapshot(ctx, "empty", v1, slicePairs(nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = Compare(ctx, empty, snapshot(t, "v1", v1), CompareOptions{Now: testNow})
	if !errors.Is(err, ErrControl) || !strings.Contains(err.Error(), "A allows nothing") {
		t.Fatalf("got %v", err)
	}
}

func TestComparePermissionsOption(t *testing.T) {
	ctx := context.Background()
	a := snapshot(t, "v1", v1)
	b, err := a.WithSchema(ctx, "v2", v2)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Compare(ctx, a, b, CompareOptions{Permissions: []string{"folder#view"}})
	if err != nil || rep.Differ != 0 || rep.AllowedA != 4 {
		t.Fatalf("got %v:\n%s", err, text(t, rep))
	}
	if _, err := Compare(ctx, a, b, CompareOptions{Permissions: []string{"folder#edit"}}); err == nil {
		t.Fatal("a pair neither side has was accepted")
	}
}

// On random schemas, Compare finds exactly what checking every subject it
// enumerates against every object and permission finds: A against itself
// differs nowhere, and against itself stripped differs everywhere A allows.
func TestCompareMatchesBruteForce(t *testing.T) {
	ctx := context.Background()
	compared, empty := 0, 0
	for i := range 150 {
		seed := uint64(i + 1)
		c := randgen.New(rand.New(rand.NewPCG(seed, seed)))
		a, err := Snapshot(ctx, "a", c.Text, slicePairs(c.Rels))
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		allowed, failed := 0, 0
		for _, sub := range subjectsOf(a) {
			ev, err := a.evaluator(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range a.permissions() {
				for _, obj := range c.Objects() {
					if obj.Type != p.typ {
						continue
					}
					res, err := ev.Check(ctx, eval.Request{Resource: obj, Permission: p.perm, Subject: sub})
					switch {
					case errors.Is(err, datastore.ErrInvalid):
					case err != nil:
						failed++
					case res == eval.Allowed:
						allowed++
					}
				}
			}
		}
		rep, err := Compare(ctx, a, a, CompareOptions{Now: testNow})
		if allowed == 0 {
			if !errors.Is(err, ErrControl) {
				t.Fatalf("seed %d: nothing is allowed, but the control passed: %v", seed, err)
			}
			empty++
			continue
		}
		if err != nil || rep.AllowedA != allowed || rep.AllowedB != allowed || rep.Differ != 0 || rep.Errors != 2*failed {
			t.Fatalf("seed %d: %v; brute force allows %d and fails %d\n%s\n%s", seed, err, allowed, failed, c.Text, text(t, rep))
		}
		stripped, err := a.stripped(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rep, err = Compare(ctx, a, stripped, CompareOptions{Now: testNow})
		if err != nil || rep.Differ != allowed || rep.AllowedB != 0 {
			t.Fatalf("seed %d: against itself stripped: %v\n%s", seed, err, text(t, rep))
		}
		compared++
	}
	t.Logf("%d cases compared, %d allowed nothing", compared, empty)
	if compared < 100 {
		t.Fatalf("only %d cases allowed anything", compared)
	}
}

// A listing's pairs outside what is compared count nowhere: one A doesn't
// have, and the ones Permissions leaves out.
func TestCompareListingScope(t *testing.T) {
	ctx := context.Background()
	a := snapshot(t, "v1", v1)
	b, err := FromListing("listing", strings.NewReader(`document:solo#view@user:dan
folder:root#view@user:carol
document:d#edit@user:fay
document:x#share@user:ann
`))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Compare(ctx, a, b, CompareOptions{Now: testNow})
	if err != nil || rep.AllowedA != 8 || rep.AllowedB != 3 || rep.Agree != 3 || rep.Differ != 5 ||
		strings.Join(rep.OnlyInB, " ") != "document#share" || len(rep.OnlyInA) != 0 || rep.Control.Expected != 8 {
		t.Fatalf("all pairs: %v\n%s", err, text(t, rep))
	}
	// Of document#view, A allows carol on q3, fay on d and dan on solo.
	rep, err = Compare(ctx, a, b, CompareOptions{Permissions: []string{"document#view"}})
	if err != nil || rep.AllowedA != 3 || rep.AllowedB != 1 || rep.Agree != 1 || rep.Differ != 2 || rep.Control.Expected != 3 {
		t.Fatalf("document#view only: %v\n%s", err, text(t, rep))
	}
}

// A subject type only one side has can't be checked on the other. Each
// side's subjects are denied on the other, worded not_in_schema, and that's
// a difference, not an error.
func TestCompareSubjectTypeOnOneSide(t *testing.T) {
	ctx := context.Background()
	var persons []string
	for _, s := range fixture {
		persons = append(persons, strings.ReplaceAll(s, "user:", "person:"))
	}
	b, err := Snapshot(ctx, "person", strings.ReplaceAll(v1, "user", "person"), rels(t, persons))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Compare(ctx, snapshot(t, "v1", v1), b, CompareOptions{Now: testNow})
	if err != nil || rep.Errors != 0 || rep.AllowedA != 8 || rep.AllowedB != 8 || rep.Differ != 16 || count(rep, OnlyA) != 8 || count(rep, OnlyB) != 8 {
		t.Fatalf("%v\n%s", err, text(t, rep))
	}
	for _, g := range rep.Groups {
		if g.Denial != "not_in_schema" {
			t.Fatalf("a denial worded %q, want not_in_schema\n%s", g.Denial, text(t, rep))
		}
	}
}

// The old system's complete access: what v1 gives over the fixture, and zed
// on the two folders, but not on document q3 inside them.
const legacyListing = `folder:root#view@user:carol
folder:q#view@user:carol
document:q3#view@user:carol
folder:root#view@user:mallory
folder:q#view@user:mallory
document:d#edit@user:fay
document:d#view@user:fay
document:solo#view@user:dan
folder:root#view@user:zed
folder:q#view@user:zed
`

// A translated grant on a folder reaches a document the old system
// restricts: the plan shows what the import gives and that it widens.
func TestPlanImport(t *testing.T) {
	ctx := context.Background()
	legacy, err := FromListing("legacy.txt", strings.NewReader(legacyListing))
	if err != nil {
		t.Fatal(err)
	}
	file := []tuple.Relationship{tuple.MustParse("folder:root#viewer@user:zed"), tuple.MustParse("document:solo#viewer@user:dan")}
	p, err := PlanImport(ctx, snapshot(t, "v1", v1), "import.txt", file, legacy, CompareOptions{Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := p.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	want := `import of import.txt into v1: 2 relationships, 1 new, 1 already stored
access the import gives: 3; takes away: 0; checks tupl couldn't answer: 0
gives: 3
       1  document view  via document#parent@folder > folder#parent@folder > folder#viewer@user; denied: unknown_subject
          e.g. user:zed document:q3
       1  folder view  via folder#parent@folder > folder#viewer@user; denied: unknown_subject
          e.g. user:zed folder:q
       1  folder view  via folder#viewer@user; denied: unknown_subject
          e.g. user:zed folder:root
after the import, against legacy.txt: 1 accesses it doesn't allow (widening); 0 it allows that tupl doesn't give; 0 checks tupl couldn't answer
widens beyond legacy.txt: 1
       1  document view  via document#parent@folder > folder#parent@folder > folder#viewer@user; denied: not listed
          e.g. user:zed document:q3
`
	if b.String() != want {
		t.Fatalf("plan:\n%s\nwant:\n%s", b.String(), want)
	}
	if p.Widening() != 1 {
		t.Fatalf("widening %d, want 1", p.Widening())
	}

	// Once the import is stored, planning it again adds nothing, but the
	// widening it left is still there and still counts.
	stored, err := Snapshot(ctx, "v1 with the import", v1, rels(t, append(append([]string{}, fixture...), "folder:root#viewer@user:zed")))
	if err != nil {
		t.Fatal(err)
	}
	again, err := PlanImport(ctx, stored, "import.txt", file, legacy, CompareOptions{Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	if again.New != 0 || count(again.Change, OnlyA) != 0 || count(again.Change, OnlyB) != 0 || again.Widening() != 1 {
		t.Fatalf("again: %d new, gives %d, takes %d, widening %d", again.New, count(again.Change, OnlyA), count(again.Change, OnlyB), again.Widening())
	}

	// An import into an empty store, its first backfill, is planned too.
	empty, err := Snapshot(ctx, "empty", v1, slicePairs(nil))
	if err != nil {
		t.Fatal(err)
	}
	first, err := PlanImport(ctx, empty, "all.txt", func() []tuple.Relationship {
		var out []tuple.Relationship
		for _, s := range fixture {
			out = append(out, tuple.MustParse(s))
		}
		return out
	}(), legacy, CompareOptions{Now: testNow})
	if err != nil || first.New != len(fixture) || count(first.Change, OnlyA) != 8 || first.Widening() != 0 {
		t.Fatalf("first backfill: %v, %+v", err, first)
	}
	// A relationship the schema doesn't allow fails the plan.
	if _, err := PlanImport(ctx, empty, "bad.txt", []tuple.Relationship{tuple.MustParse("document:x#viewer@folder:f")}, nil, CompareOptions{Now: testNow}); err == nil || !strings.Contains(err.Error(), "bad.txt") {
		t.Fatalf("a bad relationship: %v", err)
	}
}

// A file that repeats a line, as two exports joined together do, counts it
// once, and plans the same as without the repeat.
func TestPlanImportRepeatedLine(t *testing.T) {
	ctx := context.Background()
	zed := tuple.MustParse("folder:root#viewer@user:zed")
	once, err := PlanImport(ctx, snapshot(t, "v1", v1), "once.txt", []tuple.Relationship{zed}, nil, CompareOptions{Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	twice, err := PlanImport(ctx, snapshot(t, "v1", v1), "once.txt", []tuple.Relationship{zed, zed}, nil, CompareOptions{Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	if twice.New != 1 || twice.Relationships != 2 {
		t.Fatalf("%d relationships, %d new; want 2 and 1", twice.Relationships, twice.New)
	}
	var a, b bytes.Buffer
	if err := once.Change.WriteText(&a); err != nil {
		t.Fatal(err)
	}
	if err := twice.Change.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	if a.String() != b.String() {
		t.Fatalf("the repeat changed the plan:\n%s\n---\n%s", a.String(), b.String())
	}
}

// A check tupl can't answer shows in both parts of the plan and their
// counts. It denies when it happens, so it doesn't refuse the import.
func TestPlanImportShowsUnanswerableChecks(t *testing.T) {
	ctx := context.Background()
	// outside subtracts member, and member takes outside as a subject set:
	// with the relationships below, a's answer is undefined.
	const odd = `definition user {}
definition doc {
	relation everyone: user
	relation member: user | doc#outside
	permission outside = everyone - member
}
`
	before, err := Snapshot(ctx, "odd", odd, slicePairs(nil))
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := FromListing("legacy.txt", strings.NewReader("doc:x#outside@user:a\n"))
	if err != nil {
		t.Fatal(err)
	}
	file := []tuple.Relationship{tuple.MustParse("doc:x#everyone@user:a"), tuple.MustParse("doc:x#member@doc:x#outside")}
	p, err := PlanImport(ctx, before, "odd.txt", file, legacy, CompareOptions{Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := p.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	want := `import of odd.txt into odd: 2 relationships, 2 new, 0 already stored
access the import gives: 0; takes away: 0; checks tupl couldn't answer: 1
tupl couldn't answer: 1
       1  doc outside  A: cycle
          e.g. user:a doc:x
after the import, against legacy.txt: 0 accesses it doesn't allow (widening); 1 it allows that tupl doesn't give; 1 checks tupl couldn't answer
allowed by legacy.txt, not given: 1
       1  doc outside  listed; denied: cycle
          e.g. user:a doc:x
tupl couldn't answer: 1
       1  doc outside  A: cycle
          e.g. user:a doc:x
`
	if b.String() != want {
		t.Fatalf("plan:\n%s\nwant:\n%s", b.String(), want)
	}
	if p.Widening() != 0 {
		t.Fatalf("widening %d", p.Widening())
	}
}

// What can take access away comes first, in file order, then the rest:
// bans, the arrows and subject sets an exclusion's subtracted side
// reaches, and the relations a permission there uses.
func TestImportOrder(t *testing.T) {
	s, err := schema.Load(`definition user {}
definition group {
	relation member: user | group#member
}
definition folder {
	relation parent: folder
	relation blocked: user | group#member
	permission blocked_all = blocked + parent->blocked_all
}
definition doc {
	relation parent: folder
	relation viewer: user | group#member
	relation banned: user
	permission view = viewer - (banned + parent->blocked_all)
}
`)
	if err != nil {
		t.Fatal(err)
	}
	in := []string{
		"doc:a#viewer@user:x",
		"group:g#member@user:m",
		"doc:a#banned@user:b",
		"doc:b#viewer@group:g#member",
		"doc:a#parent@folder:f",
		"folder:f#parent@folder:top",
		"folder:f#blocked@group:g#member",
		"doc:b#viewer@user:y",
	}
	var rs []tuple.Relationship
	for _, line := range in {
		rs = append(rs, tuple.MustParse(line))
	}
	out, first := ImportOrder(s, rs)
	var got []string
	for _, r := range out {
		got = append(got, r.String())
	}
	want := []string{
		"group:g#member@user:m",
		"doc:a#banned@user:b",
		"doc:a#parent@folder:f",
		"folder:f#parent@folder:top",
		"folder:f#blocked@group:g#member",
		"doc:a#viewer@user:x",
		"doc:b#viewer@group:g#member",
		"doc:b#viewer@user:y",
	}
	if first != 5 || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("first %d:\n%s", first, strings.Join(got, "\n"))
	}
}

// An exclusion nested in a permission's expression is found too: in a
// union, an intersection, and the base of another exclusion. Each ban or
// block is last in the file, and comes first.
func TestImportOrderNested(t *testing.T) {
	s, err := schema.Load(`definition user {}
definition a {
	relation owner: user
	relation viewer: user
	relation banned: user
	permission view = owner + (viewer - banned)
}
definition b {
	relation viewer: user
	relation member: user
	relation banned: user
	permission view = (viewer - banned) & member
}
definition c {
	relation viewer: user
	relation banned: user
	relation blocked: user
	permission view = (viewer - banned) - blocked
}
`)
	if err != nil {
		t.Fatal(err)
	}
	var rs []tuple.Relationship
	for _, line := range []string{
		"a:x#owner@user:o", "a:x#viewer@user:v", "a:x#banned@user:z",
		"b:x#viewer@user:v", "b:x#member@user:m", "b:x#banned@user:z",
		"c:x#viewer@user:v", "c:x#banned@user:z", "c:x#blocked@user:k",
	} {
		rs = append(rs, tuple.MustParse(line))
	}
	out, first := ImportOrder(s, rs)
	var got []string
	for _, r := range out[:first] {
		got = append(got, r.String())
	}
	if want := "a:x#banned@user:z b:x#banned@user:z c:x#banned@user:z c:x#blocked@user:k"; strings.Join(got, " ") != want {
		t.Fatalf("first: %s\nwant:  %s", strings.Join(got, " "), want)
	}
}

// testNow is the moment the tests' reports judge expirations at, so that
// two runs give the same report.
var testNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

// Compare and replay judge expirations at their now, and a snapshot keeps
// an expiration long past, so a past now still sees it.
func TestNow(t *testing.T) {
	ctx := context.Background()
	const s = "use expiration\ndefinition user {}\ndefinition doc {\n  relation viewer: user | user with expiration\n  permission view = viewer\n}\n"
	load := func(name string, lines ...string) *Source {
		t.Helper()
		src, err := Snapshot(ctx, name, s, func(yield func(tuple.Relationship, error) bool) {
			for _, l := range lines {
				if !yield(tuple.MustParse(l), nil) {
					return
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		return src
	}
	// ann's access ended in 2020 on A, and never ends on B; bob's never
	// ends on either, so A always allows something, as the control needs.
	a := load("A", "doc:d#viewer@user:ann[expiration:2020-01-01T00:00:00Z]", "doc:d#viewer@user:bob")
	b := load("B", "doc:d#viewer@user:ann", "doc:d#viewer@user:bob")
	for _, c := range []struct {
		now    time.Time
		differ int
	}{
		{time.Date(2019, 12, 31, 23, 59, 59, 0, time.UTC), 0},
		{time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), 1},
	} {
		rep, err := Compare(ctx, a, b, CompareOptions{Now: c.now})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Differ != c.differ || !rep.Now.Equal(c.now) {
			t.Errorf("compare at %v: %d differ, now %v; want %d", c.now, rep.Differ, rep.Now, c.differ)
		}
		if got := text(t, rep); !strings.Contains(got, "expirations judged at "+c.now.Format(time.RFC3339Nano)+"\n") {
			t.Errorf("compare at %v: no now line in\n%s", c.now, got)
		}
		r, err := Replay(ctx, a, ReadRecords(strings.NewReader("doc:d#view@user:ann allow\n")), ReplayOptions{Now: c.now})
		if err != nil {
			t.Fatal(err)
		}
		if r.Differ != c.differ {
			t.Errorf("replay at %v: %d differ, want %d", c.now, r.Differ, c.differ)
		}
	}
}

// A record's context goes to the check, and an answer a caveat leaves open
// counts as a denial, with what it lacked as its cause.
func TestReplayCaveats(t *testing.T) {
	const schema = `caveat on_net(user_ip ipaddress, cidr string) { user_ip.in_cidr(cidr) }
definition user {}
definition document {
	relation viewer: user | user with on_net
	permission view = viewer
}`
	src, err := Snapshot(context.Background(), "caveats", schema, rels(t, []string{
		`document:d#viewer@user:ann[on_net:{"cidr":"10.0.0.0/8"}]`, "document:d#viewer@user:bob"}))
	if err != nil {
		t.Fatal(err)
	}
	records := `document:d#view@user:ann allow {"user_ip": "10.0.0.1"}
document:d#view@user:ann deny {"user_ip": "192.168.0.1"}
document:d#view@user:ann allow
document:d#view@user:bob allow
`
	rep, err := Replay(context.Background(), src, ReadRecords(strings.NewReader(records)), ReplayOptions{Name: "r.txt", Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	got := text(t, rep)
	for _, want := range []string{"replayed 4 records of r.txt against caveats: 3 agree, 1 differ, 0 errors",
		"tupl denies, the records allow: 1", "document view  conditional (missing: user_ip)", "e.g. line 3: user:ann document:d"} {
		if !strings.Contains(got, want) {
			t.Fatalf("report lacks %q:\n%s", want, got)
		}
	}
}
