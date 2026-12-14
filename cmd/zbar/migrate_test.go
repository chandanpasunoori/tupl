package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	zclient "example.com/zbar/client"
	"example.com/zbar/datastore/memory"
	"example.com/zbar/server"
	"example.com/zbar/tuple"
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

func runZbar(args ...string) (int, string, string) {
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
		{[]string{"replay", filepath.Join(dir, "differ.txt"), model}, 1, "zbar denies, the records allow: 1", ""},
		{[]string{"replay", filepath.Join(dir, "differ.txt"), model}, 1, "excluded document#banned", ""},
		{[]string{"replay", "-", model}, 0, "1 records of stdin", ""},
		{[]string{"replay", filepath.Join(dir, "bad.txt"), model}, 2, "", "line 2: the decision is \"perhaps\""},
		{[]string{"replay", filepath.Join(dir, "agree.txt"), filepath.Join(dir, "listing.txt")}, 2, "", "is a listing"},
		{[]string{"replay", filepath.Join(dir, "agree.txt")}, 2, "", "Usage:"},
	} {
		code, out, errOut := runZbar(c.args...)
		if code != c.code || !strings.Contains(out, c.out) || !strings.Contains(errOut, c.errOut) {
			t.Errorf("%v: exit %d, stdout:\n%s\nstderr:\n%s", c.args[1:], code, out, errOut)
		}
	}
}

func TestCompareCommand(t *testing.T) {
	dir := migrateFiles(t)
	model := filepath.Join(dir, "model.yaml")
	code, out, errOut := runZbar("compare", model, model, "--quiet")
	if code != 0 || !strings.Contains(out, "0 differ") || errOut != "" {
		t.Fatalf("same: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, _ = runZbar("compare", model, model, "--b-schema", filepath.Join(dir, "v2.zed"), "--quiet")
	if code != 1 || !strings.Contains(out, "B allows, A denies: 1") || !strings.Contains(out, "via document#viewer@user; denied: excluded document#banned") {
		t.Fatalf("v2: exit %d\n%s", code, out)
	}
	code, out, _ = runZbar("compare", model, filepath.Join(dir, "listing.txt"), "--json", "--quiet")
	var rep struct{ Differ, Agree int }
	if err := json.Unmarshal([]byte(out), &rep); code != 0 || err != nil || rep.Differ != 0 || rep.Agree != 1 {
		t.Fatalf("listing: exit %d, %v\n%s", code, err, out)
	}
	if code, _, errOut := runZbar("compare", model, model, "--permission", "document#edit"); code != 2 || !strings.Contains(errOut, "document#edit") {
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
	code, out, errOut := runZbar("replay", filepath.Join(dir, "agree.txt"), "server", "--server", ts.URL)
	if code != 0 || !strings.Contains(out, "cross-check on the server at") || !strings.Contains(out, "2 of 2 sampled records agree") {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
}
