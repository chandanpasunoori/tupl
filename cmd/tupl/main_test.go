package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func tupl(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func wantOutput(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("output lacks %q:\n%s", w, got)
		}
	}
}

func TestValidatePasses(t *testing.T) {
	code, out, errOut := tupl(t, "", "validate", "testdata/docs.yaml", "testdata/schemafile.yaml")
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	wantOutput(t, out,
		"ok   testdata/docs.yaml: 3 definitions, 5 relationships, 5 assertions, 0 expected relations",
		"ok   testdata/schemafile.yaml: 2 definitions, 1 relationships, 2 assertions, 0 expected relations")
}

func TestValidateFailingAssertions(t *testing.T) {
	code, out, _ := tupl(t, "", "validate", "testdata/failing.yaml")
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, out)
	}
	wantOutput(t, out,
		"testdata/failing.yaml:13: assertTrue document:readme#view@user:dan failed: got NO_PERMISSION",
		"    ✗ document:readme#view = viewer - banned",
		"      ✓ document:readme#banned@user:dan",
		"testdata/failing.yaml:15: assertFalse document:readme#viewer@user:dan failed: got HAS_PERMISSION",
		"FAIL testdata/failing.yaml: 2 problems")
}

func TestValidateSchemaErrorsPointIntoTheYAML(t *testing.T) {
	code, out, _ := tupl(t, "", "validate", "testdata/badschema.yaml")
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	wantOutput(t, out,
		`testdata/badschema.yaml:6:22: unknown type "usr" in relation document#viewer`,
		`testdata/badschema.yaml:7:32: "document" has no relation or permission "nobody"`)
}

func TestValidateBadRelationships(t *testing.T) {
	code, out, _ := tupl(t, "", "validate", "testdata/badrel.yaml")
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	wantOutput(t, out,
		"testdata/badrel.yaml:9: invalid request: document:readme#viewer@user:*: relation document#viewer doesn't allow the wildcard user:*",
		"testdata/badrel.yaml:10: invalid request: document:readme#view@user:bob: document#view is a permission",
		"testdata/badrel.yaml:11: document:readme#viewer@user:alice is listed twice (also on line 8)",
		"testdata/badrel.yaml:12: invalid request: document:readme#viewer@user:carol[ip_allowed]: relation document#viewer doesn't allow user with ip_allowed (it allows user)",
		"FAIL testdata/badrel.yaml: 4 problems")
}

func TestValidateExpectedRelations(t *testing.T) {
	code, out, _ := tupl(t, "", "validate", "testdata/expected.yaml", "testdata/expected-full.yaml")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	wantOutput(t, out, "ok   testdata/expected-full.yaml: 3 definitions, 8 relationships, 0 assertions, 3 expected relations")
	code, out, _ = tupl(t, "", "validate", "testdata/expected-bad.yaml")
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, out)
	}
	wantOutput(t, out,
		"testdata/expected-bad.yaml:14: document:readme#view: [user:alice] is <document:readme#viewer>, not <document:readme#editor>",
		"testdata/expected-bad.yaml:15: document:readme#view: [user:carol] is listed, but doesn't have it",
		"testdata/expected-bad.yaml:16: document:readme#view: user:alice is listed twice",
		"testdata/expected-bad.yaml:13: document:readme#view: [user:bob] is <document:readme#editor>, but isn't listed",
		"testdata/expected-bad.yaml:19: document:public#view: [user:bob[...]] is listed, but doesn't have it",
		`testdata/expected-bad.yaml:20: document:readme#nope: "document" has no relation or permission "nope"`,
		"FAIL testdata/expected-bad.yaml: 6 problems")
	if strings.Contains(out, "[user:*] is listed") {
		t.Fatal("[user:*] matches: no known user is denied on document:public")
	}
	if code, out, _ := tupl(t, "", "validate", "--skip-expected", "testdata/expected-bad.yaml"); code != 0 {
		t.Fatalf("with --skip-expected: exit %d\n%s", code, out)
	}
}

// Caveats in a validation file: assertions with a context, assertCaveated,
// and expected subjects marked [...] when only a caveat stands between them
// and the permission.
func TestValidateCaveats(t *testing.T) {
	code, out, _ := tupl(t, "", "validate", "testdata/caveat.yaml")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	wantOutput(t, out, "ok   testdata/caveat.yaml: 2 definitions, 3 relationships, 5 assertions, 2 expected relations")
	code, out, _ = tupl(t, "", "validate", "testdata/caveat-bad.yaml")
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, out)
	}
	wantOutput(t, out,
		"testdata/caveat-bad.yaml:15: assertTrue document:readme#view@user:alice failed: got CONDITIONAL (missing user_ip)",
		"testdata/caveat-bad.yaml:17: assertCaveated document:readme#view@user:bob failed: got HAS_PERMISSION",
		`testdata/caveat-bad.yaml:19: assertFalse: document:readme#view@user:alice with {"user_ip": 10.0.0.1}: the context after "with" must be a JSON object`,
		"testdata/caveat-bad.yaml:22: document:readme#view: [user:alice] is listed, but doesn't have it",
		"testdata/caveat-bad.yaml:21: document:readme#view: [user:alice[...]] is <document:readme#viewer>, but isn't listed",
		"FAIL testdata/caveat-bad.yaml: 5 problems")
}

func TestValidateBadFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := map[string]string{
		"unknown key":   "schema: 'definition user {}'\nrelations: x\n",
		"not a mapping": "- a\n- b\n",
		"no schema":     "relationships: ''\n",
		"bad yaml":      "schema: [\n",
		"bad assertion": "schema: 'definition user {}'\nassertions:\n  assertMaybe: []\n",
	}
	for name, body := range cases {
		code, out, errOut := tupl(t, "", "validate", write(strings.ReplaceAll(name, " ", "_")+".yaml", body))
		if code != 1 {
			t.Errorf("%s: exit %d\n%s%s", name, code, out, errOut)
		}
	}
	if code, _, _ := tupl(t, "", "validate", filepath.Join(dir, "missing.yaml")); code != 1 {
		t.Errorf("missing file: exit %d", code)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"nope"}, {"schema"}, {"schema", "nope"}, {"validate"}, {"schema", "validate"}, {"validate", "--bogus"}} {
		if code, _, _ := tupl(t, "", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code, out, _ := tupl(t, "", "help"); code != 0 || !strings.Contains(out, "tupl validate") {
		t.Errorf("help: %d %s", code, out)
	}
}

const messy = "definition user {}\ndefinition doc {\n  relation viewer: user|user:*\n  permission view = viewer+viewer - viewer // why\n}\n"

const tidy = "definition user {}\n\ndefinition doc {\n\trelation viewer: user | user:*\n\tpermission view = (viewer + viewer) - viewer // why\n}\n"

func TestSchemaFmt(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s.zed")
	if err := os.WriteFile(p, []byte(messy), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := tupl(t, "", "schema", "fmt", p); code != 0 || out != tidy {
		t.Fatalf("fmt: %d\n%q", code, out)
	}
	if code, out, _ := tupl(t, "", "schema", "fmt", "--check", p); code != 1 || strings.TrimSpace(out) != p {
		t.Fatalf("--check on a messy file: %d %q", code, out)
	}
	if code, _, errOut := tupl(t, "", "schema", "fmt", "-w", p); code != 0 {
		t.Fatalf("-w: %d %s", code, errOut)
	}
	if b, _ := os.ReadFile(p); string(b) != tidy {
		t.Fatalf("-w wrote %q", b)
	}
	if code, out, _ := tupl(t, "", "schema", "fmt", "--check", p); code != 0 || out != "" {
		t.Fatalf("--check on a tidy file: %d %q", code, out)
	}
	if code, out, _ := tupl(t, messy, "schema", "fmt"); code != 0 || out != tidy {
		t.Fatalf("stdin: %d %q", code, out)
	}
	if code, _, errOut := tupl(t, "definition {", "schema", "fmt"); code != 1 || !strings.Contains(errOut, "<stdin>:1:12: expected a type name") {
		t.Fatalf("stdin error: %d %q", code, errOut)
	}
	if code, _, _ := tupl(t, "", "schema", "fmt", "-w"); code != 2 {
		t.Fatalf("-w without files: %d", code)
	}
}

func TestSchemaValidate(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("good.zed", tidy)
	warn := write("warn.zed", messy)
	bad := write("bad.zed", "definition doc {\n  relation viewer: usr\n}\n")
	if code, out, _ := tupl(t, "", "schema", "validate", good); code != 0 || !strings.Contains(out, "ok   "+good+": 2 definitions") {
		t.Fatalf("good: %d %s", code, out)
	}
	code, out, _ := tupl(t, "", "schema", "validate", warn)
	if code != 0 || !strings.Contains(out, warn+":4:3: warning: permission \"view\" mixes operators without parentheses") {
		t.Fatalf("warnings: %d %s", code, out)
	}
	if code, out, _ := tupl(t, "", "schema", "validate", "--strict", warn); code != 1 || !strings.Contains(out, "FAIL "+warn+": 1 warning") {
		t.Fatalf("--strict: %d %s", code, out)
	}
	if code, out, _ := tupl(t, "", "schema", "validate", bad, good); code != 1 || !strings.Contains(out, bad+":2:20: unknown type \"usr\"") || !strings.Contains(out, "ok   "+good) {
		t.Fatalf("bad: %d %s", code, out)
	}
}

// tupl version names the build: the module version, and the Go version.
func TestVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version"} {
		code, out, errOut := tupl(t, "", arg)
		if code != 0 || errOut != "" || !strings.HasPrefix(out, "tupl ") || !strings.Contains(out, runtime.Version()) {
			t.Errorf("tupl %s: exit %d, stdout %q, stderr %q", arg, code, out, errOut)
		}
	}
}
