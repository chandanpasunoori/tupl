package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/tupl/datastore/memory"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/gen/tupl/v1/tuplv1connect"
	"github.com/chandanpasunoori/tupl/server"
)

const clientSchema = `definition user {}
definition team {
	relation member: user | team#member
}
definition doc {
	relation owner: user
	relation viewer: user | user:* | team#member
	relation banned: user
	permission view = (owner + viewer) - banned
}
`

// remote starts a server and returns a key for each scope. The CLI reaches it
// through TUPL_SERVER.
func remote(t *testing.T) map[server.Scope]string {
	t.Helper()
	cfg := server.Config{Datastore: memory.New()}
	keys := map[server.Scope]string{}
	for _, sc := range []server.Scope{server.ScopeCheck, server.ScopeRead, server.ScopeWrite, server.ScopeAdmin} {
		secret, line := server.NewKey(sc.String(), sc)
		k, err := server.ParseKey(line)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Keys = append(cfg.Keys, k)
		keys[sc] = secret
	}
	srv, err := server.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Setenv("TUPL_SERVER", ts.URL)
	return keys
}

func TestClientCommands(t *testing.T) {
	keys := remote(t)
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	as := func(scope server.Scope) { t.Setenv("TUPL_KEY", keys[scope]) }
	ok := func(stdin string, args ...string) string {
		t.Helper()
		code, out, errOut := tupl(t, stdin, args...)
		if code != 0 {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		return out
	}

	as(server.ScopeAdmin)
	wantOutput(t, ok("", "schema", "write", write("s.zed", clientSchema)), "written at ")
	if got := ok("", "schema", "read"); got != clientSchema {
		t.Fatalf("schema read:\n%s", got)
	}

	as(server.ScopeWrite)
	ok("", "rel", "write", "doc:1#owner@user:ann", "team:eng#member@user:bob", "doc:1#viewer@team:eng#member")
	ok("doc:1#banned@user:mal\n// a comment\n\ndoc:1#viewer@user:mal\n", "rel", "write", "-")
	code, _, errOut := tupl(t, "", "rel", "write", "--create", "doc:1#owner@user:ann")
	if code != 2 || !strings.Contains(errOut, "already exists") {
		t.Fatalf("create of an existing relationship: %d %s", code, errOut)
	}

	as(server.ScopeAdmin)
	var big strings.Builder
	for i := range 2500 {
		fmt.Fprintf(&big, "doc:big%04d#viewer@user:bob\n", i)
	}
	wantOutput(t, ok("", "rel", "import", write("big.txt", big.String())), "imported 2500")

	as(server.ScopeCheck)
	wantOutput(t, ok("", "check", "doc:1", "view", "user:bob"), "allowed (at ")
	code, out, _ := tupl(t, "", "check", "doc:1", "view", "user:mal")
	if code != 1 || !strings.Contains(out, "denied") {
		t.Fatalf("a denied check: %d %s", code, out)
	}
	code, _, errOut = tupl(t, "", "check", "--explain", "doc:1", "view", "user:bob")
	if code != 2 || !strings.Contains(errOut, "permission_denied") {
		t.Fatalf("explain with a check key: %d %s", code, errOut)
	}
	as(server.ScopeRead)
	wantOutput(t, ok("", "check", "--explain", "doc:1", "view", "user:bob"), "✓ doc:1#view = (owner + viewer) - banned", "✓ team:eng#member@user:bob")
	wantOutput(t, ok("", "expand", "doc:1", "viewer"), "doc:1#viewer: [team:eng#member, user:mal]")
	if got := ok("", "lookup", "subjects", "doc:1", "view", "user"); got != "ann\nbob\n" {
		t.Fatalf("lookup subjects: %q", got)
	}
	resources := ok("", "lookup", "resources", "doc", "view", "user:bob")
	if n := strings.Count(resources, "\n"); n != 2501 || !strings.HasPrefix(resources, "1\nbig0000\n") {
		t.Fatalf("lookup resources: %d lines", n)
	}
	if n := strings.Count(ok("", "rel", "read", "doc"), "\n"); n != 2504 {
		t.Fatalf("rel read: %d relationships", n)
	}
	if got := ok("", "rel", "read", "--subject", "user:mal"); got != "doc:1#banned@user:mal\ndoc:1#viewer@user:mal\n" {
		t.Fatalf("rel read by subject: %q", got)
	}
	if n := strings.Count(ok("", "rel", "export"), "\n"); n != 2505 {
		t.Fatalf("rel export: %d relationships", n)
	}

	as(server.ScopeAdmin)
	next := strings.Replace(strings.Replace(clientSchema, "\trelation banned: user\n", "", 1), " - banned", "", 1)
	diff := ok("", "schema", "diff", write("next.zed", next))
	wantOutput(t, diff, "relation doc#banned removed", "orphaned: relation doc#banned removed (1)", "  doc:1#banned@user:mal")
	code, _, errOut = tupl(t, "", "schema", "write", filepath.Join(dir, "next.zed"))
	if code != 2 || !strings.Contains(errOut, "orphan") {
		t.Fatalf("an orphaning write: %d %s", code, errOut)
	}
	wantOutput(t, ok("", "schema", "write", "--dry-run", filepath.Join(dir, "next.zed")), "dry run: nothing written")
	wantOutput(t, ok("", "rel", "delete", "--where", "doc", "--subject", "user:bob", "--dry-run"), "deleted 2500")
	wantOutput(t, ok("", "rel", "delete", "--where", "doc", "--subject", "user:bob", "--limit", "1000", "--allow-partial"), "deleted 1000", "more match")
	ok("", "rel", "delete", "doc:1#banned@user:mal")
	wantOutput(t, ok("", "schema", "write", filepath.Join(dir, "next.zed")), "written at ")

	t.Setenv("TUPL_KEY", "tupl_wrong")
	code, _, errOut = tupl(t, "", "check", "doc:1", "view", "user:bob")
	if code != 2 || !strings.Contains(errOut, "unauthenticated") {
		t.Fatalf("a wrong key: %d %s", code, errOut)
	}
	code, _, errOut = tupl(t, "", "check", "--server", "http://127.0.0.1:1", "doc:1", "view", "user:bob")
	if code != 2 || !strings.Contains(errOut, "tupl:") {
		t.Fatalf("no server: %d %s", code, errOut)
	}
	for _, args := range [][]string{{"check", "doc:1"}, {"lookup"}, {"lookup", "things"}, {"rel"}, {"rel", "fly"}, {"rel", "write"}, {"schema", "write"}, {"expand"}} {
		if code, _, _ := tupl(t, "", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

// fakePerms answers every check with a result the client doesn't trust.
type fakePerms struct {
	tuplv1connect.UnimplementedPermissionsServiceHandler
	result tuplv1.Result
}

func (f fakePerms) Check(context.Context, *connect.Request[tuplv1.CheckRequest]) (*connect.Response[tuplv1.CheckResponse], error) {
	return connect.NewResponse(&tuplv1.CheckResponse{Result: f.result, Allowed: true}), nil
}

// The client rule: anything but an explicit RESULT_HAS_PERMISSION is not
// allowed, even when allowed says otherwise. RESULT_CONDITIONAL says so;
// anything else is a denial.
func TestCheckDeniesUnlessHasPermission(t *testing.T) {
	for _, r := range []tuplv1.Result{tuplv1.Result_RESULT_UNSPECIFIED, tuplv1.Result_RESULT_CONDITIONAL, tuplv1.Result(42)} {
		mux := http.NewServeMux()
		mux.Handle(tuplv1connect.NewPermissionsServiceHandler(fakePerms{result: r}))
		ts := httptest.NewServer(mux)
		code, out, _ := tupl(t, "", "check", "--server", ts.URL, "doc:1", "view", "user:a")
		ts.Close()
		want := "denied"
		if r == tuplv1.Result_RESULT_CONDITIONAL {
			want = "conditional"
		}
		if code != 1 || !strings.HasPrefix(out, want) {
			t.Errorf("result %v: exit %d %q; want %s", r, code, out, want)
		}
	}
}

func TestParseAnywhere(t *testing.T) {
	cases := []struct {
		args []string
		pos  []string
		x    bool
		n    string
	}{
		{[]string{"a", "b"}, []string{"a", "b"}, false, ""},
		{[]string{"-x", "a", "b"}, []string{"a", "b"}, true, ""},
		{[]string{"a", "-x", "b"}, []string{"a", "b"}, true, ""},
		{[]string{"a", "b", "--x"}, []string{"a", "b"}, true, ""},
		{[]string{"a", "--n", "v", "b", "-x"}, []string{"a", "b"}, true, "v"},
		{[]string{"a", "--", "-x", "b"}, []string{"a", "-x", "b"}, false, ""},
		{[]string{"--", "-"}, []string{"-"}, false, ""},
		{[]string{"a", "--", "b", "-x", "--n", "v"}, []string{"a", "b", "-x", "--n", "v"}, false, ""},
	}
	for _, c := range cases {
		fs := flags("t", io.Discard)
		x := fs.Bool("x", false, "")
		n := fs.String("n", "", "")
		pos, err := parseAnywhere(fs, c.args)
		if err != nil || !slices.Equal(pos, c.pos) || *x != c.x || *n != c.n {
			t.Errorf("%q: positional %q, -x %v, -n %q, %v", c.args, pos, *x, *n, err)
		}
	}
}

// Every command that takes flags accepts them before or after its other
// arguments, as the help shows them.
func TestFlagsAnywhere(t *testing.T) {
	keys := remote(t)
	dir := t.TempDir()
	schemaFile := filepath.Join(dir, "s.zed")
	if err := os.WriteFile(schemaFile, []byte(clientSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	messy := filepath.Join(dir, "messy.zed")
	if err := os.WriteFile(messy, []byte("definition user {}\ndefinition doc { relation a: user\n relation b: user\n permission p = a + b - a }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TUPL_KEY", keys[server.ScopeAdmin])
	if code, out, errOut := tupl(t, "", "schema", "write", schemaFile); code != 0 {
		t.Fatalf("setup: %s%s", out, errOut)
	}
	if code, out, errOut := tupl(t, "", "rel", "write", "doc:1#viewer@user:bob", "doc:2#viewer@user:bob"); code != 0 {
		t.Fatalf("setup: %s%s", out, errOut)
	}
	pairs := []struct {
		before, after []string
		code          int
		want          string
	}{
		{[]string{"validate", "--skip-expected", "testdata/expected-bad.yaml"}, []string{"validate", "testdata/expected-bad.yaml", "--skip-expected"}, 0, "ok"},
		{[]string{"schema", "validate", "--strict", messy}, []string{"schema", "validate", messy, "--strict"}, 1, "FAIL"},
		{[]string{"schema", "fmt", "--check", messy}, []string{"schema", "fmt", messy, "--check"}, 1, messy},
		{[]string{"check", "--explain", "doc:1", "view", "user:bob"}, []string{"check", "doc:1", "view", "user:bob", "--explain"}, 0, "✓ doc:1#viewer@user:bob"},
		{[]string{"check", "--consistency", "full", "doc:1", "view", "user:bob"}, []string{"check", "doc:1", "--consistency", "full", "view", "user:bob"}, 0, "allowed"},
		{[]string{"expand", "--consistency", "full", "doc:1", "viewer"}, []string{"expand", "doc:1", "viewer", "--consistency", "full"}, 0, "user:bob"},
		{[]string{"lookup", "resources", "--consistency", "full", "doc", "view", "user:bob"}, []string{"lookup", "resources", "doc", "view", "user:bob", "--consistency", "full"}, 0, "1\n2\n"},
		{[]string{"schema", "write", "--dry-run", schemaFile}, []string{"schema", "write", schemaFile, "--dry-run"}, 0, "dry run"},
		{[]string{"rel", "read", "--subject", "user:bob", "doc"}, []string{"rel", "read", "doc", "--subject", "user:bob"}, 0, "doc:2#viewer@user:bob"},
		{[]string{"rel", "write", "--create", "doc:3#viewer@user:bob"}, []string{"rel", "write", "doc:4#viewer@user:bob", "--create"}, 0, "written at"},
		{[]string{"rel", "delete", "--dry-run", "--where", "doc", "--subject", "user:bob"}, []string{"rel", "delete", "--where", "doc", "--subject", "user:bob", "--dry-run"}, 0, "deleted 4"},
		{[]string{"rel", "write", "--", "doc:5#viewer@user:bob"}, []string{"rel", "write", "doc:6#viewer@user:bob", "--"}, 0, "written at"},
	}
	for _, p := range pairs {
		for _, args := range [][]string{p.before, p.after} {
			code, out, errOut := tupl(t, "", args...)
			if code != p.code || !strings.Contains(out, p.want) {
				t.Errorf("%q: exit %d, want %d with %q\n%s%s", args, code, p.code, p.want, out, errOut)
			}
		}
	}
	if code, _, _ := tupl(t, "", "key", "new", "--scope", "read", "--name", "x", "extra"); code != 2 {
		t.Errorf("key new with a stray argument: exit %d", code)
	}
}
