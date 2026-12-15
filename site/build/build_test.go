package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func noLinks(string) string { return "" }

func TestMarkdownBlocks(t *testing.T) {
	src := "# Title `x`\n\nA *b* **c** `<d>` [e](f.md#g).\nnext line\n\n## Same\n\n## Same\n\n" +
		"- one\n- two\n  - nested `n`\n- three\n\n1. first\n2. second\n\n> quoted\n\n---\n\n" +
		"| A | B |\n| :-- | --: |\n| `a|b` | 2 |\n\n```go\nfunc f() {}\n```\n"
	src += "\n[the `tupl` **tool**](t.md) and [`x`](y.md)\n"
	p := Convert(src, func(s string) string { return "rewritten/" + s })
	for _, want := range []string{
		`<h1 id="title-x">Title <code>x</code></h1>`,
		`<p>A <em>b</em> <strong>c</strong> <code>&lt;d&gt;</code> <a href="rewritten/f.md#g">e</a>. next line</p>`,
		`<h2 id="same">Same</h2>`,
		`<h2 id="same-2">Same</h2>`,
		"<ul>\n<li>one</li>\n<li>two\n<ul>\n<li>nested <code>n</code></li>\n</ul>\n</li>\n<li>three</li>\n</ul>",
		"<ol>\n<li>first</li>\n<li>second</li>\n</ol>",
		"<blockquote>\n<p>quoted</p>\n</blockquote>",
		"<hr>",
		`<th>A</th><th class="right">B</th>`,
		`<td><code>a|b</code></td><td class="right">2</td>`,
		`<pre class="code" data-lang="go"><code><span class="k">func</span> f() {}</code></pre>`,
		`<p><a href="rewritten/t.md">the <code>tupl</code> <strong>tool</strong></a> and <a href="rewritten/y.md"><code>x</code></a></p>`,
	} {
		if !strings.Contains(p.HTML, want) {
			t.Errorf("no %q in\n%s", want, p.HTML)
		}
	}
	if p.Title != "Title x" {
		t.Errorf("title %q", p.Title)
	}
	if !slices.Equal(p.Links, []string{"f.md#g", "t.md", "y.md"}) {
		t.Errorf("links %q", p.Links)
	}
	if len(p.Headings) != 3 || p.Headings[2].ID != "same-2" {
		t.Errorf("headings %+v", p.Headings)
	}
}

// Nothing in markdown becomes markup it didn't ask for.
func TestMarkdownEscapes(t *testing.T) {
	p := Convert("<script>alert(1)</script> & [x](javascript:alert(1)) \x009\x00 \x017\x01\n\n```\n<b>\n```\n", noLinks)
	for _, bad := range []string{"<script", "<b>", "javascript:"} {
		if strings.Contains(p.HTML, bad) {
			t.Errorf("%q in\n%s", bad, p.HTML)
		}
	}
	if !strings.Contains(p.HTML, "&lt;script&gt;") || !strings.Contains(p.HTML, "&amp;") {
		t.Errorf("not escaped:\n%s", p.HTML)
	}
}

// Every doc of the repository converts, and links only where the site can.
func TestDocsConvert(t *testing.T) {
	for _, d := range docs {
		b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(d.src)))
		if err != nil {
			t.Fatal(err)
		}
		p := Convert(string(b), func(s string) string { return docLink(d, s) })
		if p.Title == "" || len(p.HTML) < len(b)/2 {
			t.Errorf("%s: title %q, %d bytes of HTML from %d", d.src, p.Title, len(p.HTML), len(b))
		}
	}
}

func TestLinks(t *testing.T) {
	sdks := doc{src: "docs/sdks.md", out: "docs/sdks/"}
	for in, want := range map[string]string{
		"../sdk/ts/README.md":     "ts/",
		"server.md#consistency":   "../server/#consistency",
		"../README.md":            "../",
		"#retries":                "#retries",
		"https://example.com/x":   "https://example.com/x",
		"../sdk/conformance":      "",
		"../datastore/memory.go":  "",
		"../sdk/zig/README.md#ok": "zig/#ok",
	} {
		if got := docLink(sdks, in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
	readme := doc{src: "README.md", out: "docs/"}
	if got := docLink(readme, "docs/server.md"); got != "server/" {
		t.Errorf("from the README: %q", got)
	}
	for _, c := range [][3]string{{"", "docs/", "docs/"}, {"docs/", "docs/", "./"}, {"docs/sdks/ts/", "docs/", "../../"}, {"docs/a/", "docs/b/", "../b/"}} {
		if got := rel(c[0], c[1]); got != c[2] {
			t.Errorf("rel(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
	if base("index.html") != "" || base("docs/sdks/ts/index.html") != "../../../" {
		t.Error("base")
	}
}

func TestCut(t *testing.T) {
	text := "func A() {\n\tx := 1\n\t\ty\n\t// Output:\n}\nfunc B() {\n}\n"
	got, err := cut(text, "func A() {", "// Output:")
	if err != nil || got != "x := 1\n\ty" {
		t.Fatalf("%q, %v", got, err)
	}
	if _, err := cut(text, "func C()", "}"); err == nil {
		t.Error("a missing start should fail")
	}
	if _, err := cut(text, "func B() {", "// Output:"); err == nil {
		t.Error("a missing end should fail")
	}
	if _, err := cut(text+"func A() {\n", "func A() {", "}"); err == nil {
		t.Error("a start found twice should fail")
	}
	if got, _ := cut("a\nb\n", "", ""); got != "a\nb" {
		t.Errorf("the whole file: %q", got)
	}
}

// Every snippet's source is there, and is code, not an empty cut.
func TestSnippetSources(t *testing.T) {
	got, err := cutSnippets(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 9 {
		t.Fatalf("%d snippets", len(got))
	}
	for _, s := range got {
		if len(strings.Split(s.Code, "\n")) < 10 || !strings.Contains(s.Code, "readme") {
			t.Errorf("%s: %q", s.File, s.Code)
		}
	}
}

func TestHighlight(t *testing.T) {
	for _, c := range []struct{ lang, code, want string }{
		{"go", `x := "a<b" // c`, `x := <span class="s">&#34;a&lt;b&#34;</span> <span class="c">// c</span>`},
		{"python", "s = \"\"\"\nx\n\"\"\"", "s = <span class=\"s\">&#34;&#34;&#34;\nx\n&#34;&#34;&#34;</span>"},
		{"rust", "\"a\nb\"", "<span class=\"s\">&#34;a\nb&#34;</span>"},
		{"c", "\"a\nb\"", "<span class=\"s\">&#34;a</span>\nb<span class=\"s\">&#34;</span>"},
		{"", "definition user {}", `<span class="k">definition</span> user {}`},
		{"nope", "<x>", "&lt;x&gt;"},
		{"zig", "const x = 10;", `<span class="k">const</span> x = <span class="n">10</span>;`},
	} {
		if got := Highlight(c.lang, c.code); got != c.want {
			t.Errorf("%s %q:\n got %q\nwant %q", c.lang, c.code, got, c.want)
		}
	}
}

// The landing page's answers are the engine's, and say why.
func TestStory(t *testing.T) {
	st, err := tellStory()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"user:alice":   "document:readme#editor@user:alice",
		"user:bob":     "document:readme#parent@folder:docs|folder:docs#viewer@user:bob",
		"user:mallory": "document:readme#banned@user:mallory",
		"user:carol":   "document:readme#editor: no relationship grants user:carol|folder:docs#viewer: no relationship grants user:carol",
	}
	for _, c := range st.Checks {
		if got := strings.Join(c.Why, "|"); got != want[c.Subject] {
			t.Errorf("%s: %q", c.Subject, got)
		}
		if c.Banned != (c.Subject == "user:mallory") {
			t.Errorf("%s banned=%v", c.Subject, c.Banned)
		}
	}
}

// A site with every kind of fault is refused, each one named.
func TestCheckSite(t *testing.T) {
	dir := t.TempDir()
	meta := `<meta http-equiv="Content-Security-Policy" content="` + strings.ReplaceAll(csp, "'", "&#39;") + `">`
	page := func(name, body string) {
		t.Helper()
		if err := write(filepath.Join(dir, name), []byte("<html><head>"+meta+"</head><body>"+body+"</body></html>")); err != nil {
			t.Fatal(err)
		}
	}
	page("index.html", `<a href="docs/">ok</a> <a href="docs/#top">ok</a> <a href="#here">ok</a><p id="here"></p> <a href="https://example.com">ok</a>`)
	page("docs/index.html", `<h1 id="top"></h1><a href="../">ok</a><script type="module" src="../app.js"></script>`)
	if err := write(filepath.Join(dir, "app.js"), nil); err != nil {
		t.Fatal(err)
	}
	if err := checkSite(dir, true); err != nil {
		t.Fatalf("a good site: %v", err)
	}

	page("bad.html", `<a href="nowhere/">x</a> <a href="docs/#gone">x</a> <img src="https://cdn.example.com/a.png">`+
		`<a href="/docs/">x</a> <a href="docs">x</a> <a href="#missing">x</a>`)
	// Each kind of inline script or style on a page of its own, since a
	// page reports only the first.
	page("style.html", `<div style="color:red"></div>`)
	page("handler.html", `<button onclick="x()"></button>`)
	page("script.html", `<script>alert(1)</script>`)
	page("link.html", `<a href="javascript:alert(1)">x</a>`)
	if err := write(filepath.Join(dir, "nocsp.html"), []byte("<html></html>")); err != nil {
		t.Fatal(err)
	}
	err := checkSite(dir, true)
	if err == nil {
		t.Fatal("a bad site passed")
	}
	for _, want := range []string{
		`href="nowhere/": no such file`,
		`href="docs/#gone": no id "gone"`,
		`src="https://cdn.example.com/a.png": an asset from elsewhere`,
		`href="/docs/": a link from the root`,
		`href="docs": a folder`,
		`href="#missing": no id "missing"`,
		`style.html: inline script or style ("style=")`,
		`handler.html: inline script or style ("onclick=")`,
		`script.html: inline script or style ("<script>")`,
		`link.html: inline script or style ("javascript:")`,
		`nocsp.html: no content security policy`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in\n%v", want, err)
		}
	}
}

// The whole site builds from the repository, without the engine, and
// passes its own checks.
func TestBuild(t *testing.T) {
	js := t.TempDir()
	for _, f := range []string{"theme.js", "site.js", "hero.js", "playground.js"} {
		if err := write(filepath.Join(js, f), []byte("//")); err != nil {
			t.Fatal(err)
		}
	}
	out := t.TempDir()
	if err := build(config{root: filepath.Join("..", ".."), out: out, js: js, wasm: false}); err != nil {
		t.Fatal(err)
	}
	home, err := os.ReadFile(filepath.Join(out, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{Name, "RESULT_HAS_PERMISSION", `id="tab-zig"`, `id="tab-node"`, `require(<span class="s">&#34;tupl-client&#34;</span>)`,
		`"subject":"user:mallory"`, "document:readme#banned@user:mallory"} {
		if !strings.Contains(string(home), want) {
			t.Errorf("no %q on the landing page", want)
		}
	}
	for _, d := range docs {
		if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(d.out), "index.html")); err != nil {
			t.Error(err)
		}
	}
}
