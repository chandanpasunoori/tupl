package main

import (
	"errors"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// The content security policy every page carries: nothing but the site's
// own files, no inline script or style, and WebAssembly for the engine.
const csp = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'none'"

var (
	attrRe = regexp.MustCompile(`\s(href|src)="([^"]*)"`)
	idRe   = regexp.MustCompile(`\sid="([^"]*)"`)
	cspRe  = regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]*)">`)
	// Things a page must not hold: inline handlers and styles, and scripts
	// that aren't files.
	inlineRe = regexp.MustCompile(`\son[a-z]+=|\sstyle=|<script>|<script(\s+type="module")?\s*>|javascript:`)
)

// checkSite reads every page of the site in out: each link and asset must
// be a file of the site (and each #fragment an id on its page), no asset may
// come from anywhere else, and each page carries the policy above and no
// inline script or style.
func checkSite(out string, wasm bool) error {
	pages := map[string]string{} // site path -> HTML
	err := filepath.WalkDir(out, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !strings.HasSuffix(p, ".html") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		r, _ := filepath.Rel(out, p)
		pages[filepath.ToSlash(r)] = string(b)
		return nil
	})
	if err != nil {
		return err
	}
	ids := map[string]map[string]bool{}
	for p, text := range pages {
		ids[p] = map[string]bool{}
		for _, m := range idRe.FindAllStringSubmatch(text, -1) {
			ids[p][html.UnescapeString(m[1])] = true
		}
	}
	var problems []string
	names := make([]string, 0, len(pages))
	for p := range pages {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		text := pages[p]
		if m := cspRe.FindStringSubmatch(text); m == nil || html.UnescapeString(m[1]) != csp {
			problems = append(problems, p+": no content security policy, or not the site's")
		}
		if m := inlineRe.FindString(text); m != "" {
			problems = append(problems, fmt.Sprintf("%s: inline script or style (%q)", p, strings.TrimSpace(m)))
		}
		for _, m := range attrRe.FindAllStringSubmatch(text, -1) {
			attr, target := m[1], html.UnescapeString(m[2])
			if err := checkLink(out, p, attr, target, ids, wasm); err != nil {
				problems = append(problems, fmt.Sprintf("%s: %s=%q: %v", p, attr, target, err))
			}
		}
	}
	if len(problems) > 0 {
		return errors.New("the site's checks:\n  " + strings.Join(problems, "\n  "))
	}
	return nil
}

func checkLink(out, page, attr, target string, ids map[string]map[string]bool, wasm bool) error {
	switch {
	case target == "":
		return errors.New("empty")
	case strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "//"):
		if attr == "src" {
			return errors.New("an asset from elsewhere")
		}
		return nil
	case strings.HasPrefix(target, "mailto:"):
		return nil
	case strings.Contains(target, ":"):
		return errors.New("a link the site doesn't make")
	case strings.HasPrefix(target, "/"):
		// The site may be served from a folder (GitHub Pages serves a
		// project's at /name/), so every link is relative.
		return errors.New("a link from the root; make it relative")
	}
	file, frag, _ := strings.Cut(target, "#")
	dest := page
	if file != "" {
		dest = path.Join(path.Dir(page), file)
		if strings.HasPrefix(dest, "..") {
			return errors.New("outside the site")
		}
		if strings.HasSuffix(file, "/") || file == "." || file == ".." {
			dest = path.Join(dest, "index.html")
		}
		if !wasm && strings.HasPrefix(dest, "playground/") && (strings.HasSuffix(dest, ".wasm") || strings.HasSuffix(dest, "wasm_exec.js")) {
			return nil
		}
		st, err := os.Stat(filepath.Join(out, filepath.FromSlash(dest)))
		if err != nil {
			return errors.New("no such file")
		}
		if st.IsDir() {
			return errors.New("a folder; link its index.html with a trailing /")
		}
	}
	if frag != "" {
		set, ok := ids[dest]
		if !ok || !set[frag] {
			return fmt.Errorf("no id %q on %s", frag, dest)
		}
	}
	return nil
}
