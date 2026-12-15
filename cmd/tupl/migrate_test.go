package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	zb "github.com/chandanpasunoori/tupl"
	zclient "github.com/chandanpasunoori/tupl/client"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/server"
	"github.com/chandanpasunoori/tupl/tuple"
)

const migrateSchema = `definition user {}
definition document {
  relation viewer: user
  relation banned: user
  permission view = viewer - banned
}
`

const migrateRels = `document:a#viewer@user:ann
document:a#viewer@user:bob
document:a#banned@user:bob
`

func migrateFiles(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	yaml := "schema: |-\n" + indent(migrateSchema) + "relationships: |-\n" + indent(migrateRels)
	for name, body := range map[string]string{
		"model.yaml":  yaml,
		"v2.zed":      strings.Replace(migrateSchema, "viewer - banned", "viewer", 1),
		"agree.txt":   "document:a#view@user:ann allow\ndocument:a#view@user:bob deny\n",
		"differ.txt":  "document:a#view@user:ann allow\ndocument:a#view@user:bob allow\n",
		"bad.txt":     "document:a#view@user:ann allow\ndocument:a#view@user:bob perhaps\n",
		"listing.txt": "document:a#view@user:ann\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func indent(s string) string {
	var b strings.Builder
	for line := range strings.Lines(s) {
		b.WriteString("  " + line)
	}
	return b.String()
}

func runTupl(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, strings.NewReader("document:a#view@user:ann allow\n"), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestReplayCommand(t *testing.T) {
	dir := migrateFiles(t)
	model := filepath.Join(dir, "model.yaml")
	for _, c := range []struct {
		args        []string
		code        int
		out, errOut string
	}{
		{[]string{"replay", filepath.Join(dir, "agree.txt"), model}, 0, "2 records", ""},
		{[]string{"replay", filepath.Join(dir, "differ.txt"), model}, 1, "tupl denies, the records allow: 1", ""},
		{[]string{"replay", filepath.Join(dir, "differ.txt"), model}, 1, "excluded document#banned", ""},
		{[]string{"replay", "-", model}, 0, "1 records of stdin", ""},
		{[]string{"replay", filepath.Join(dir, "bad.txt"), model}, 2, "", "line 2: the decision is \"perhaps\""},
		{[]string{"replay", filepath.Join(dir, "agree.txt"), filepath.Join(dir, "listing.txt")}, 2, "", "is a listing"},
		{[]string{"replay", filepath.Join(dir, "agree.txt")}, 2, "", "Usage:"},
	} {
		code, out, errOut := runTupl(c.args...)
		if code != c.code || !strings.Contains(out, c.out) || !strings.Contains(errOut, c.errOut) {
			t.Errorf("%v: exit %d, stdout:\n%s\nstderr:\n%s", c.args[1:], code, out, errOut)
		}
	}
}

func TestCompareCommand(t *testing.T) {
	dir := migrateFiles(t)
	model := filepath.Join(dir, "model.yaml")
	code, out, errOut := runTupl("compare", model, model, "--quiet")
	if code != 0 || !strings.Contains(out, "0 differ") || errOut != "" {
		t.Fatalf("same: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, _ = runTupl("compare", model, model, "--b-schema", filepath.Join(dir, "v2.zed"), "--quiet")
	if code != 1 || !strings.Contains(out, "B allows, A denies: 1") || !strings.Contains(out, "via document#viewer@user; denied: excluded document#banned") {
		t.Fatalf("v2: exit %d\n%s", code, out)
	}
	code, out, _ = runTupl("compare", model, filepath.Join(dir, "listing.txt"), "--json", "--quiet")
	var rep struct{ Differ, Agree int }
	if err := json.Unmarshal([]byte(out), &rep); code != 0 || err != nil || rep.Differ != 0 || rep.Agree != 1 {
		t.Fatalf("listing: exit %d, %v\n%s", code, err, out)
	}
	if code, _, errOut := runTupl("compare", model, model, "--permission", "document#edit"); code != 2 || !strings.Contains(errOut, "document#edit") {
		t.Fatalf("an unknown permission: exit %d\n%s", code, errOut)
	}
}

// replay against a server reads it at one revision and cross-checks there.
func TestReplayCommandFromServer(t *testing.T) {
	ctx := context.Background()
	srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	c := zclient.New(ts.URL, "")
	if _, err := c.WriteSchema(ctx, migrateSchema); err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(migrateRels) {
		if _, err := c.Grant(ctx, tuple.MustParse(strings.TrimSpace(line))); err != nil {
			t.Fatal(err)
		}
	}
	dir := migrateFiles(t)
	code, out, errOut := runTupl("replay", filepath.Join(dir, "agree.txt"), "server", "--server", ts.URL)
	if code != 0 || !strings.Contains(out, "cross-check on the server at") || !strings.Contains(out, "2 of 2 sampled records agree") {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
}

// rel import with --legacy refuses an import that widens access beyond the
// old system, and keeps refusing on a rerun after one was let through: the
// whole store is judged, not just what an import adds.
func TestImportGuard(t *testing.T) {
	ctx := context.Background()
	srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	c := zclient.New(ts.URL, "")
	if _, err := c.WriteSchema(ctx, migrateSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Grant(ctx, tuple.MustParse("document:a#viewer@user:ann")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file, legacy, more := filepath.Join(dir, "import.txt"), filepath.Join(dir, "legacy.txt"), filepath.Join(dir, "more.txt")
	for name, body := range map[string]string{
		// cy on c is what the old system allows; ann on b is not.
		file:   "document:c#viewer@user:cy\ndocument:b#viewer@user:ann\n",
		legacy: "document:a#view@user:ann\ndocument:c#view@user:cy\n",
		more:   "document:d#viewer@user:dee\n",
	} {
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	annOnB := func() bool {
		ok, err := c.Using(zb.Full()).Check(ctx, zb.User("ann").Can("view").On("document", "b"))
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	srvFlag := []string{"--server", ts.URL, "--quiet"}
	rel := func(args ...string) (int, string, string) {
		return runTupl(append(append([]string{"rel", "import"}, args...), srvFlag...)...)
	}

	code, out, errOut := rel(file, "--dry-run", "--legacy", legacy)
	if code != 1 || !strings.Contains(out, "2 relationships, 2 new") || !strings.Contains(out, "1 accesses it doesn't allow (widening)") ||
		!strings.Contains(out, "e.g. user:ann document:b") || annOnB() {
		t.Fatalf("dry run: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, errOut = rel(file, "--legacy", legacy)
	if code != 1 || !strings.Contains(errOut, "refused: after this import, 1 accesses would widen beyond") || strings.Contains(out, "imported") || annOnB() {
		t.Fatalf("refused: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, errOut = rel(file, "--legacy", legacy, "--allow-widening")
	if code != 0 || !strings.Contains(out, "imported 2") || !strings.Contains(out, "imported with 1 accesses widening") || !annOnB() {
		t.Fatalf("allowed: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, errOut = rel(file, "--legacy", legacy)
	if code != 1 || !strings.Contains(out, "0 new, 2 already stored") || !strings.Contains(errOut, "refused") {
		t.Fatalf("a rerun without --allow-widening: exit %d\n%s\n%s", code, out, errOut)
	}
	// Another import, of nothing that widens, is still refused: the store
	// already widens beyond the listing.
	code, _, errOut = rel(more, "--legacy", legacy)
	if code != 1 || !strings.Contains(errOut, "refused") {
		t.Fatalf("an import after the widening: exit %d\n%s", code, errOut)
	}
	code, out, _ = rel(more, "--dry-run")
	if code != 0 || !strings.Contains(out, "access the import gives: 1") || strings.Contains(out, "widening") {
		t.Fatalf("a dry run without a listing: exit %d\n%s", code, out)
	}
	if ok, err := c.Using(zb.Full()).Check(ctx, zb.User("dee").Can("view").On("document", "d")); err != nil || ok {
		t.Fatalf("the dry run wrote: dee can view d (%v)", err)
	}
	if code, _, errOut := rel(more, "--allow-widening"); code != 2 || !strings.Contains(errOut, "--allow-widening needs --legacy") {
		t.Fatalf("--allow-widening alone: exit %d\n%s", code, errOut)
	}
	if code, out, _ := rel(more); code != 0 || !strings.Contains(out, "imported 1") {
		t.Fatalf("a plain import: exit %d\n%s", code, out)
	}
}

// An import stopped after any batch never leaves access the finished import
// wouldn't give: the ban, which an exclusion subtracts, goes in first. A
// rerun then reaches the planned state.
func TestImportStoppedPartway(t *testing.T) {
	defer func(n int, f func(int) error) { importBatch, afterBatch = n, f }(importBatch, afterBatch)
	importBatch = 1
	file := filepath.Join(t.TempDir(), "import.txt")
	// File order puts the ban last, after the grant it must outweigh.
	body := "document:b#viewer@user:x1\ndocument:b#viewer@user:x2\ndocument:b#viewer@user:mal\ndocument:b#banned@user:mal\n"
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for k := 1; k <= 3; k++ {
		srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv.Handler())
		c := zclient.New(ts.URL, "")
		if _, err := c.WriteSchema(ctx, migrateSchema); err != nil {
			t.Fatal(err)
		}
		can := func(who string) bool {
			ok, err := c.Using(zb.Full()).Check(ctx, zb.User(who).Can("view").On("document", "b"))
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		afterBatch = func(n int) error {
			if n == k {
				return errors.New("stopped by the test")
			}
			return nil
		}
		code, _, errOut := runTupl("rel", "import", file, "--server", ts.URL)
		if code != 2 || !strings.Contains(errOut, "stopped by the test") {
			t.Fatalf("stopped after batch %d: exit %d, %s", k, code, errOut)
		}
		if can("mal") {
			t.Fatalf("stopped after batch %d, the banned user can view", k)
		}
		afterBatch = nil
		code, out, errOut := runTupl("rel", "import", file, "--server", ts.URL)
		if code != 0 || !strings.Contains(out, "imported 4") || !can("x1") || !can("x2") || can("mal") {
			t.Fatalf("the rerun after batch %d: exit %d, %s%s", k, code, out, errOut)
		}
		ts.Close()
	}
}
