package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A snippet is code on the landing page, cut from a file the tests run, so
// what the page shows is code that works.
type snippet struct {
	id    string // the tab's, in the page
	lang  string // for the highlighter
	label string // the tab's
	file  string
	// The code is the lines after the one holding from, up to the line
	// holding to; with neither, the whole file.
	from, to string
	run      string // how it's run, under it
}

var snippets = []snippet{
	{"go", "go", "Go", "example_test.go", "func Example() {", "// Output:", "embedded, over the memory store: go test -run Example"},
	{"ts", "ts", "TypeScript", "sdk/ts/examples/quickstart.ts", "", "", "against a server: node examples/quickstart.ts"},
	{"node", "js", "Node.js", "sdk/ts/examples/quickstart.cjs", "", "", "CommonJS, against a server: node examples/quickstart.cjs"},
	{"python", "python", "Python", "sdk/python/examples/quickstart.py", "", "", "against a server: uv run python examples/quickstart.py"},
	{"rust", "rust", "Rust", "sdk/rust/examples/quickstart.rs", "", "", "against a server: cargo run --example quickstart"},
	{"java", "java", "Java", "sdk/java/src/test/java/io/github/chandanpasunoori/tupl/examples/Quickstart.java", "", "", "against a server: the tests run it"},
	{"c", "c", "C", "sdk/c/examples/quickstart.c", "", "", "against a server: make examples"},
	{"cpp", "cpp", "C++", "sdk/cpp/examples/quickstart.cpp", "", "", "against a server: make examples"},
	{"zig", "zig", "Zig", "sdk/zig/examples/quickstart.zig", "", "", "against a server: make examples"},
}

type snippetView struct {
	ID, Lang, Label, File, Run, Code string
}

func cutSnippets(root string) ([]snippetView, error) {
	var out []snippetView
	for _, s := range snippets {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(s.file)))
		if err != nil {
			return nil, fmt.Errorf("a snippet's source: %w", err)
		}
		code, err := cut(string(b), s.from, s.to)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.file, err)
		}
		out = append(out, snippetView{ID: s.id, Lang: s.lang, Label: s.label, File: s.file, Run: s.run, Code: code})
	}
	return out, nil
}

// cut returns the lines between the one holding from and the next holding
// to, dedented. Each marker must be found, and from only once.
func cut(text, from, to string) (string, error) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if from == "" && to == "" {
		return strings.Join(lines, "\n"), nil
	}
	start := -1
	for i, l := range lines {
		if strings.Contains(l, from) {
			if start >= 0 {
				return "", fmt.Errorf("%q is there twice", from)
			}
			start = i
		}
	}
	if start < 0 {
		return "", fmt.Errorf("no %q", from)
	}
	end := -1
	for i := start + 1; i < len(lines); i++ {
		if strings.Contains(lines[i], to) {
			end = i
			break
		}
	}
	if end < 0 {
		return "", fmt.Errorf("no %q after %q", to, from)
	}
	return dedent(lines[start+1 : end]), nil
}

func dedent(lines []string) string {
	prefix := ""
	first := true
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		lead := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		if first || !strings.HasPrefix(lead, prefix) {
			prefix = commonPrefix(prefix, lead, first)
		}
		first = false
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.TrimPrefix(l, prefix)
	}
	return strings.Join(out, "\n")
}

func commonPrefix(a, b string, first bool) string {
	if first {
		return b
	}
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	return a[:i]
}
