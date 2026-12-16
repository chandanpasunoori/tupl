// Command build writes the website, a static site, to site/dist:
//
//	go run ./site/build
//
// It converts the docs (the README, docs/*.md and the SDK READMEs), cuts the
// landing page's code from files the tests run, works out the landing page's
// checks with the engine itself, builds the playground's engine to
// WebAssembly, and then checks every link and asset. Any of those that fails
// fails the build.
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"html/template"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/chandanpasunoori/tupl/internal/playground"
)

// Name is the project's name wherever the site shows it.
const Name = "tupl"

type config struct {
	root string // the repository
	out  string
	js   string // the compiled TypeScript
	wasm bool   // build the engine; the tests leave it out
	// playground, if set, is where the standalone playground goes too.
	playground string
}

func main() {
	var c config
	flag.StringVar(&c.root, "root", ".", "the repository")
	flag.StringVar(&c.out, "out", "site/dist", "where the site goes")
	flag.StringVar(&c.js, "js", "site/.ts-out", "the compiled TypeScript")
	flag.BoolVar(&c.wasm, "wasm", true, "build the playground's engine")
	flag.StringVar(&c.playground, "playground", "", "also build the standalone playground, as tupl serves it, in this folder")
	flag.Parse()
	if err := build(c); err != nil {
		fmt.Fprintln(os.Stderr, "site:", err)
		os.Exit(1)
	}
}

// A doc is a markdown file of the repository, as a page of the site.
type doc struct {
	src   string // in the repository
	out   string // the page's directory in the site, ending in /
	title string // in the navigation
	group string
}

var docs = []doc{
	{"README.md", "docs/", "Overview", "Start"},
	{"docs/concepts.md", "docs/concepts/", "Concepts", "Start"},
	{"docs/schema.md", "docs/schema/", "Schema language", "Reference"},
	{"docs/server.md", "docs/server/", "Server", "Reference"},
	{"docs/api.md", "docs/api/", "API", "Reference"},
	{"docs/operations.md", "docs/operations/", "Operations", "Reference"},
	{"docs/datastore.md", "docs/datastores/", "Datastores", "Reference"},
	{"docs/migration.md", "docs/migration/", "Migrating to tupl", "Reference"},
	{"docs/benchmarks.md", "docs/benchmarks/", "Benchmarks", "Reference"},
	{"docs/comparison.md", "docs/comparison/", "Compared with others", "Reference"},
	{"docs/sdks.md", "docs/sdks/", "SDKs and Go", "SDKs"},
	{"sdk/ts/README.md", "docs/sdks/ts/", "TypeScript", "SDKs"},
	{"sdk/python/README.md", "docs/sdks/python/", "Python", "SDKs"},
	{"sdk/rust/README.md", "docs/sdks/rust/", "Rust", "SDKs"},
	{"sdk/java/README.md", "docs/sdks/java/", "Java", "SDKs"},
	{"sdk/c/README.md", "docs/sdks/c/", "C", "SDKs"},
	{"sdk/cpp/README.md", "docs/sdks/cpp/", "C++", "SDKs"},
	{"sdk/zig/README.md", "docs/sdks/zig/", "Zig", "SDKs"},
	{"sdk/conformance/README.md", "docs/sdks/conformance/", "Conformance cases", "SDKs"},
}

type navGroup struct {
	Name  string
	Items []navItem
}

type navItem struct {
	Title, Href string
	Current     bool
}

// view is what a template gets.
type view struct {
	Name     string
	Title    string
	Base     string // from the page to the site's root: "", "../", ...
	Page     string // home, docs, playground
	Main     template.HTML
	Nav      []navGroup
	TOC      []Heading
	Snippets []snippetView
	Denials  []denial
	Story    *story
	Scripts  []string // modules, from assets/js
	// Standalone is the playground on its own, as tupl serves it: no
	// links to the docs, which aren't there.
	Standalone bool
}

func build(c config) error {
	// Empty the folder rather than remove it, so a server running in it
	// keeps serving.
	old, err := os.ReadDir(c.out)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range old {
		if err := os.RemoveAll(filepath.Join(c.out, e.Name())); err != nil {
			return err
		}
	}
	src := filepath.Join(c.root, "site", "src")
	layout, err := template.New("layout.html").Funcs(template.FuncMap{
		"hl":  func(lang, code string) template.HTML { return template.HTML(Highlight(lang, code)) },
		"csp": func() string { return csp },
		// marks colours an explanation's ✓ and ✗.
		"marks": func(text string) template.HTML {
			r := strings.NewReplacer("✓", `<span class="yes">✓</span>`, "✗", `<span class="no">✗</span>`)
			return template.HTML(r.Replace(html.EscapeString(text)))
		},
	}).ParseFiles(filepath.Join(src, "layout.html"))
	if err != nil {
		return err
	}
	var renderTo func(out, page, file string, v view) error
	render := func(page, file string, v view) error { return renderTo(c.out, page, file, v) }
	renderTo = func(out, page, file string, v view) error {
		t, err := layout.Clone()
		if err == nil {
			_, err = t.ParseFiles(filepath.Join(src, file))
		}
		if err != nil {
			return err
		}
		v.Name, v.Base = Name, base(page)
		var b bytes.Buffer
		if err := t.ExecuteTemplate(&b, "layout.html", v); err != nil {
			return fmt.Errorf("%s: %w", page, err)
		}
		return write(filepath.Join(out, filepath.FromSlash(page)), b.Bytes())
	}

	// The docs.
	for _, d := range docs {
		text, err := os.ReadFile(filepath.Join(c.root, filepath.FromSlash(d.src)))
		if err != nil {
			return fmt.Errorf("a doc: %w", err)
		}
		p := Convert(string(text), func(target string) string { return docLink(d, target) })
		title := p.Title
		if d.src == "README.md" {
			title = d.title
		}
		if err := render(d.out+"index.html", "docs.html", view{Title: title, Page: "docs", Main: template.HTML(p.HTML),
			Nav: nav(d.out), TOC: p.Headings, Scripts: []string{"site.js"}}); err != nil {
			return err
		}
	}

	// The landing page.
	snips, err := cutSnippets(c.root)
	if err != nil {
		return err
	}
	denials, err := readDenials(c.root)
	if err != nil {
		return err
	}
	st, err := tellStory()
	if err != nil {
		return err
	}
	if err := render("index.html", "index.html", view{Title: Name, Page: "home", Snippets: snips, Denials: denials, Story: st,
		Scripts: []string{"site.js", "hero.js"}}); err != nil {
		return err
	}
	if err := render("playground/index.html", "playground.html", view{Title: "Playground", Page: "playground",
		Scripts: []string{"playground.js"}}); err != nil {
		return err
	}
	// GitHub Pages: serve the files as they are, without Jekyll.
	if err := write(filepath.Join(c.out, ".nojekyll"), nil); err != nil {
		return err
	}

	if err := copyDir(filepath.Join(src, "assets"), filepath.Join(c.out, "assets")); err != nil {
		return err
	}
	js := filepath.FromSlash(c.js)
	if !filepath.IsAbs(js) {
		js = filepath.Join(c.root, js)
	}
	if err := copyDir(js, filepath.Join(c.out, "assets", "js")); err != nil {
		return fmt.Errorf("the compiled TypeScript (run tsc first): %w", err)
	}
	if c.wasm {
		if err := buildEngine(c); err != nil {
			return err
		}
	}
	if err := checkSite(c.out, c.wasm); err != nil {
		return err
	}
	if c.playground != "" {
		return standalone(c, renderTo)
	}
	return nil
}

// standalone builds the playground on its own, as tupl serves it, in
// c.playground: the page at the root with no links to the docs, its
// assets, and the engine, gzipped, from the site's build.
func standalone(c config, renderTo func(out, page, file string, v view) error) error {
	if !c.wasm {
		return errors.New("the standalone playground needs the engine; don't pass -wasm=false")
	}
	dir := c.playground
	old, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range old {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	if err := renderTo(dir, "index.html", "playground.html", view{Title: "Playground", Page: "playground",
		Scripts: []string{"playground.js"}, Standalone: true}); err != nil {
		return err
	}
	if err := copyDir(filepath.Join(c.out, "assets"), filepath.Join(dir, "assets")); err != nil {
		return err
	}
	for _, name := range []string{"wasm_exec.js", loaderLicense} {
		b, err := os.ReadFile(filepath.Join(c.out, "playground", name))
		if err != nil {
			return err
		}
		if err := write(filepath.Join(dir, name), b); err != nil {
			return err
		}
	}
	for _, name := range playground.Engines {
		engine, err := os.ReadFile(filepath.Join(c.out, "playground", name))
		if err != nil {
			return err
		}
		var z bytes.Buffer
		zw, err := gzip.NewWriterLevel(&z, gzip.BestCompression)
		if err != nil {
			return err
		}
		if _, err := zw.Write(engine); err != nil {
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}
		if err := write(filepath.Join(dir, name+".gz"), z.Bytes()); err != nil {
			return err
		}
	}
	return checkSite(dir, true)
}

// base is the way from page up to the site's root.
func base(page string) string {
	return strings.Repeat("../", strings.Count(page, "/"))
}

// rel is the link from the page in directory from to the site path to.
func rel(from, to string) string {
	f := strings.Split(strings.TrimSuffix(from, "/"), "/")
	t := strings.Split(to, "/")
	if from == "" {
		f = nil
	}
	i := 0
	for i < len(f) && i < len(t)-1 && f[i] == t[i] {
		i++
	}
	r := strings.Repeat("../", len(f)-i) + strings.Join(t[i:], "/")
	if r == "" {
		return "./"
	}
	return r
}

// docLink rewrites a link in doc d: to another doc's page, kept as it is
// for the web, or "" for a file of the repository, which the site doesn't
// have.
func docLink(d doc, target string) string {
	if strings.HasPrefix(target, "#") || strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
		return target
	}
	file, frag, _ := strings.Cut(target, "#")
	p := path.Clean(path.Join(path.Dir(d.src), file))
	for _, o := range docs {
		if o.src == p {
			l := rel(d.out, o.out)
			if frag != "" {
				l += "#" + frag
			}
			return l
		}
	}
	return ""
}

func nav(current string) []navGroup {
	var out []navGroup
	for _, d := range docs {
		if len(out) == 0 || out[len(out)-1].Name != d.group {
			out = append(out, navGroup{Name: d.group})
		}
		g := &out[len(out)-1]
		g.Items = append(g.Items, navItem{Title: d.title, Href: rel(current, d.out), Current: d.out == current})
	}
	return out
}

func write(name string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	return os.WriteFile(name, data, 0o644)
}

func copyDir(from, to string) error {
	if _, err := os.Stat(from); err != nil {
		return err
	}
	return filepath.WalkDir(from, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		r, _ := filepath.Rel(from, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return write(filepath.Join(to, r), b)
	})
}

// buildEngine compiles site/engine to WebAssembly with the installed Go,
// next to the wasm_exec.js of the same Go, twice: tupl.wasm without CEL
// (the nocel tag), which a page loads first, and tupl-cel.wasm with it,
// three times the size, which a page loads only when a schema's caveat
// says it needs CEL.
func buildEngine(c config) error {
	dir := filepath.Join(c.out, "playground")
	for _, e := range []struct{ name, tags string }{{"tupl.wasm", "nocel"}, {"tupl-cel.wasm", ""}} {
		out, err := filepath.Abs(filepath.Join(dir, e.name))
		if err != nil {
			return err
		}
		cmd := exec.Command("go", "build", "-trimpath", "-tags", e.tags, "-ldflags=-s -w", "-o", out, "./site/engine")
		cmd.Dir = c.root
		cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
		if b, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("building %s: %w\n%s", e.name, err, b)
		}
	}
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return fmt.Errorf("go env GOROOT: %w", err)
	}
	root := strings.TrimSpace(string(goroot))
	js, err := os.ReadFile(filepath.Join(root, "lib", "wasm", "wasm_exec.js"))
	if err != nil {
		return err
	}
	if err := write(filepath.Join(dir, "wasm_exec.js"), js); err != nil {
		return err
	}
	// wasm_exec.js says its license is in Go's LICENSE file, so that file
	// goes with it. Homebrew keeps it beside GOROOT rather than in it.
	for _, p := range []string{filepath.Join(root, "LICENSE"), filepath.Join(root, "..", "LICENSE")} {
		if license, err := os.ReadFile(p); err == nil {
			return write(filepath.Join(dir, loaderLicense), license)
		}
	}
	return fmt.Errorf("no LICENSE in %s or beside it, to ship with wasm_exec.js", root)
}

// loaderLicense is Go's LICENSE, which governs wasm_exec.js, shipped beside it.
const loaderLicense = "wasm_exec.js.LICENSE"

// A denial is a reply every SDK must refuse to read as an allowed check.
type denial struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

func readDenials(root string) ([]denial, error) {
	b, err := os.ReadFile(filepath.Join(root, "sdk", "conformance", "deny.json"))
	if err != nil {
		return nil, err
	}
	var f struct {
		Replies []denial `json:"replies"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("deny.json: %w", err)
	}
	if len(f.Replies) == 0 {
		return nil, errors.New("deny.json has no replies")
	}
	return f.Replies, nil
}
