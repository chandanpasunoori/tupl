package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	zclient "github.com/chandanpasunoori/tupl/client"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/server"
	"github.com/chandanpasunoori/tupl/tuple"
)

const expirySchema = `use expiration
definition user {}
definition document {
  relation viewer: user | user with expiration
}
`

const roundTripSchema = `use expiration
caveat on_net(user_ip ipaddress, cidr string) {
  user_ip.in_cidr(cidr)
}
definition user {}
definition document {
  relation viewer: user | user with expiration | user with on_net | user with on_net and expiration
}
`

// An expiration, to the microsecond, and a caveat with its context survive
// write, read, export and an import into another server.
func TestExpirationRoundTrip(t *testing.T) {
	ctx := context.Background()
	serve := func() string {
		srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		if _, err := zclient.New(ts.URL, "").WriteSchema(ctx, roundTripSchema); err != nil {
			t.Fatal(err)
		}
		return ts.URL
	}
	a, b := serve(), serve()
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second).Add(123456 * time.Microsecond).Format(time.RFC3339Nano)
	written := []string{"document:d#viewer@user:ann", "document:d#viewer@user:bob[expiration:" + at + "]",
		`document:d#viewer@user:cy[on_net:{"cidr":"10.0.0.0/8"}]`, "document:d#viewer@user:di[on_net][expiration:" + at + "]"}
	rels := strings.Join(written, "\n") + "\n"
	if code, out, errOut := runTupl(append([]string{"rel", "write", "--server", a}, written...)...); code != 0 {
		t.Fatalf("rel write: %d %s %s", code, out, errOut)
	}
	for _, cmd := range [][]string{{"rel", "read", "document"}, {"rel", "export"}} {
		code, out, errOut := runTupl(append(cmd, "--server", a)...)
		if code != 0 || out != rels {
			t.Fatalf("%v: %d %q %s; want %q", cmd, code, out, errOut, rels)
		}
	}
	// check and lookups take a context; a caveat it leaves open is
	// conditional, which exits like a denial.
	in, out := `{"user_ip": "10.0.0.1"}`, `{"user_ip": "192.168.0.1"}`
	for _, x := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"check", "document:d", "viewer", "user:cy", "--context", in}, 0, "allowed"},
		{[]string{"check", "document:d", "viewer", "user:cy", "--context", out}, 1, "denied"},
		{[]string{"check", "document:d", "viewer", "user:cy"}, 1, "conditional, missing user_ip"},
		{[]string{"check", "document:d", "viewer", "user:cy", "--explain"}, 1, "? document:d#viewer@user:cy"},
		{[]string{"lookup", "resources", "document", "viewer", "user:cy", "--context", in}, 0, "d\n"},
		{[]string{"lookup", "subjects", "document:d", "viewer", "user", "--context", out}, 0, "ann\nbob\n"},
	} {
		code, got, errOut := runTupl(append(x.args, "--server", a)...)
		if code != x.code || !strings.Contains(got, x.want) {
			t.Errorf("%v: exit %d %q %s; want %d and %q", x.args, code, got, errOut, x.code, x.want)
		}
	}
	if code, _, errOut := runTupl("check", "document:d", "viewer", "user:cy", "--context", "[1]", "--server", a); code == 0 || !strings.Contains(errOut, "--context must be a JSON object") {
		t.Errorf("a context that isn't an object: exit %d, %s", code, errOut)
	}
	file := filepath.Join(t.TempDir(), "export.txt")
	if err := os.WriteFile(file, []byte(rels), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runTupl("rel", "import", file, "--server", b, "--quiet"); code != 0 {
		t.Fatalf("rel import: %d %s %s", code, out, errOut)
	}
	if code, out, _ := runTupl("rel", "export", "--server", b); code != 0 || out != rels {
		t.Fatalf("export after import: %d %q, want %q", code, out, rels)
	}
	// One that has passed is refused.
	code, _, errOut := runTupl("rel", "write", "--server", a, "document:d#viewer@user:cy[expiration:2020-01-01T00:00:00Z]")
	if code == 0 || !strings.Contains(errOut, "has already passed") {
		t.Fatalf("a past expiration: exit %d, %s", code, errOut)
	}
}

// A validation file's now decides what has expired; its relationships load
// as written, even with an expiration long past.
func TestValidateNow(t *testing.T) {
	dir := t.TempDir()
	file := func(name, now, expectedViewers string) string {
		body := "schema: |-\n" + indent(expirySchema) +
			"relationships: |-\n  document:d#viewer@user:ann[expiration:2020-01-01T00:00:00Z]\n  document:d#viewer@user:bob\n" +
			"now: " + now + "\n" +
			"validation:\n  document:d#viewer:\n" + expectedViewers
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	before := file("before.yaml", "2019-12-31T23:59:59Z",
		"    - \"[user:ann] is <document:d#viewer>\"\n    - \"[user:bob] is <document:d#viewer>\"\n")
	if code, out, errOut := runTupl("validate", before); code != 0 {
		t.Fatalf("before the expiration: %d %s %s", code, out, errOut)
	}
	after := file("after.yaml", "2020-01-01T00:00:00Z", "    - \"[user:bob] is <document:d#viewer>\"\n")
	if code, out, errOut := runTupl("validate", after); code != 0 {
		t.Fatalf("at the expiration: %d %s %s", code, out, errOut)
	}
	// The same expectations at the other moment fail.
	wrong := file("wrong.yaml", "2020-01-01T00:00:00Z",
		"    - \"[user:ann] is <document:d#viewer>\"\n    - \"[user:bob] is <document:d#viewer>\"\n")
	if code, _, _ := runTupl("validate", wrong); code == 0 {
		t.Fatal("ann counted after her expiration")
	}
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("schema: |-\n"+indent(expirySchema)+"now: tomorrow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runTupl("validate", bad); code == 0 || !strings.Contains(out+errOut, "now must be an RFC 3339 time") {
		t.Fatalf("now: tomorrow: exit %d, %q %q", code, out, errOut)
	}
	// An assertion flips across the expiration.
	flip := func(name, now, assertions string) string {
		p := filepath.Join(dir, name)
		body := "schema: |-\n" + indent(expirySchema) +
			"relationships: |-\n  document:d#viewer@user:ann[expiration:2020-01-01T00:00:00Z]\n" +
			"now: " + now + "\nassertions:\n" + assertions
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		now, assertion string
		code           int
	}{
		{"2019-12-31T23:59:59.999999Z", "  assertTrue:\n    - document:d#viewer@user:ann\n", 0},
		{"2019-12-31T23:59:59.999999Z", "  assertFalse:\n    - document:d#viewer@user:ann\n", 1},
		{"2020-01-01T00:00:00Z", "  assertFalse:\n    - document:d#viewer@user:ann\n", 0},
		{"2020-01-01T00:00:00Z", "  assertTrue:\n    - document:d#viewer@user:ann\n", 1},
	} {
		if code, out, errOut := runTupl("validate", flip("flip.yaml", c.now, c.assertion)); code != c.code {
			t.Errorf("at %s, %q: exit %d, want %d: %s %s", c.now, strings.TrimSpace(c.assertion), code, c.code, out, errOut)
		}
	}
}

func TestMigrateNow(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	viewSchema := strings.Replace(expirySchema, "relation viewer: user | user with expiration", "relation viewer: user | user with expiration\n  permission view = viewer", 1)
	a := write("a.yaml", "schema: |-\n"+indent(viewSchema)+"relationships: |-\n  document:d#viewer@user:ann[expiration:2020-01-01T00:00:00Z]\n  document:d#viewer@user:bob\n")
	b := write("b.yaml", "schema: |-\n"+indent(viewSchema)+"relationships: |-\n  document:d#viewer@user:ann\n  document:d#viewer@user:bob\n")
	if code, out, errOut := runTupl("compare", a, b, "--quiet", "--now", "2019-06-01T00:00:00Z"); code != 0 || !strings.Contains(out, "expirations judged at 2019-06-01T00:00:00Z") {
		t.Fatalf("compare before the expiration: exit %d\n%s%s", code, out, errOut)
	}
	if code, out, errOut := runTupl("compare", a, b, "--quiet", "--now", "2020-06-01T00:00:00Z"); code != 1 {
		t.Fatalf("compare after the expiration: exit %d, want 1 (they differ)\n%s%s", code, out, errOut)
	}
	if code, _, errOut := runTupl("compare", a, b, "--now", "soon"); code != 2 || !strings.Contains(errOut, "RFC 3339") {
		t.Fatalf("a bad --now: exit %d, %s", code, errOut)
	}
	// A server judges at its own time, so its cross-check can't go with --now.
	ctx := context.Background()
	srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	if _, err := zclient.New(ts.URL, "").WriteSchema(ctx, viewSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := zclient.New(ts.URL, "").Grant(ctx, tuple.MustParse("document:d#viewer@user:bob")); err != nil {
		t.Fatal(err)
	}
	records := write("records.txt", "document:d#view@user:bob allow\n")
	code, _, errOut := runTupl("replay", records, "server", "--server", ts.URL, "--now", "2019-06-01T00:00:00Z")
	if code != 2 || !strings.Contains(errOut, "--cross-check 0") {
		t.Fatalf("replay on a server with --now and a cross-check: exit %d, %s", code, errOut)
	}
	if code, out, errOut := runTupl("replay", records, "server", "--server", ts.URL, "--now", "2019-06-01T00:00:00Z", "--cross-check", "0"); code != 0 || !strings.Contains(out, "expirations judged at 2019-06-01T00:00:00Z") {
		t.Fatalf("replay on a server with --now and no cross-check: exit %d\n%s%s", code, out, errOut)
	}
}
