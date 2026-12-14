package main

import (
	"html"
	"strings"
	"unicode"
)

// A small highlighter, run when the site is built so pages carry no
// highlighting script: comments, strings, numbers and keywords, for the
// languages the docs show. Everything else is escaped text.

type syntax struct {
	line     []string // line comment starts
	block    bool     // /* ... */
	quotes   string   // string delimiters
	spans    string   // the delimiters of strings that may span lines
	triple   bool     // """ and ''' strings
	keywords map[string]bool
}

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

var cLike = "if else for while do return break continue switch case default goto sizeof struct enum union typedef static const void int char bool long unsigned signed float double extern inline"

var syntaxes = map[string]syntax{
	"go":     {line: []string{"//"}, block: true, quotes: "\"'`", spans: "`", keywords: words("package import func return if else for range var const type struct interface map chan go defer select switch case default break continue nil true false err error string int bool byte any")},
	"ts":     {line: []string{"//"}, block: true, quotes: "\"'`", spans: "`", keywords: words("import from export const let var function return if else for of in await async new class interface type extends implements throw try catch finally true false null undefined this void")},
	"python": {line: []string{"#"}, quotes: "\"'", triple: true, keywords: words("import from def return if elif else for in while with as async await class try except finally raise True False None and or not lambda pass yield is")},
	"rust":   {line: []string{"//"}, block: true, quotes: "\"", spans: "\"", keywords: words("use fn let mut pub struct enum impl trait for in if else match return async await move loop while break continue mod crate self Self Some None Ok Err true false as ref where dyn")},
	"java":   {line: []string{"//"}, block: true, quotes: "\"'", triple: true, keywords: words("import package public private protected static final class interface record enum new return if else for while try catch finally throw throws void var true false null this extends implements")},
	"c":      {line: []string{"//"}, block: true, quotes: "\"'", keywords: words(cLike + " NULL true false include define")},
	"cpp":    {line: []string{"//"}, block: true, quotes: "\"'", keywords: words(cLike + " namespace using auto class public private template typename try catch throw nullptr true false const_cast static_cast std")},
	"zig":    {line: []string{"//"}, quotes: "\"'", keywords: words("const var fn pub return if else for while try catch defer errdefer struct enum union error switch orelse null undefined true false comptime test")},
	"shell":  {line: []string{"#"}, quotes: "\"'", keywords: words("export cd if then fi for do done")},
	"json":   {quotes: "\"", keywords: words("true false null")},
	"yaml":   {line: []string{"#"}, quotes: "\"'", keywords: words("true false null")},
	"zed":    {line: []string{"//"}, block: true, quotes: "\"", keywords: words("definition relation permission nil caveat with use import partial")},
}

var aliases = map[string]string{
	"typescript": "ts", "js": "ts", "javascript": "ts", "mjs": "ts",
	"py": "python", "rs": "rust", "h": "c", "c++": "cpp", "hpp": "cpp",
	"sh": "shell", "bash": "shell", "console": "shell", "zsh": "shell",
	"yml": "yaml", "schema": "zed",
}

// Highlight returns code as escaped HTML with spans for its tokens. Code
// with no language that reads like a schema is highlighted as one.
func Highlight(lang, code string) string {
	lang = strings.ToLower(lang)
	if a, ok := aliases[lang]; ok {
		lang = a
	}
	if lang == "" && strings.HasPrefix(strings.TrimSpace(code), "definition ") {
		lang = "zed"
	}
	sx, ok := syntaxes[lang]
	if !ok {
		return html.EscapeString(code)
	}
	var out strings.Builder
	span := func(class, text string) {
		out.WriteString(`<span class="` + class + `">`)
		out.WriteString(html.EscapeString(text))
		out.WriteString("</span>")
	}
	rs := []rune(code)
	for i := 0; i < len(rs); {
		rest := string(rs[i:])
		if c := lineComment(sx, rest); c {
			j := i
			for j < len(rs) && rs[j] != '\n' {
				j++
			}
			span("c", string(rs[i:j]))
			i = j
			continue
		}
		if sx.block && strings.HasPrefix(rest, "/*") {
			end := strings.Index(rest[2:], "*/")
			n := len([]rune(rest))
			if end >= 0 {
				n = len([]rune(rest[:end+4]))
			}
			span("c", string(rs[i:i+n]))
			i += n
			continue
		}
		if sx.triple && (strings.HasPrefix(rest, `"""`) || strings.HasPrefix(rest, "'''")) {
			end := strings.Index(rest[3:], rest[:3])
			n := len(rs) - i
			if end >= 0 {
				n = len([]rune(rest[:3+end+3]))
			}
			span("s", string(rs[i:i+n]))
			i += n
			continue
		}
		r := rs[i]
		if strings.ContainsRune(sx.quotes, r) {
			spans := strings.ContainsRune(sx.spans, r)
			j := i + 1
			for j < len(rs) && rs[j] != r && (rs[j] != '\n' || spans) {
				if rs[j] == '\\' && r != '`' {
					j++
				}
				j++
			}
			if j < len(rs) && rs[j] == r {
				j++ // the closing quote
			}
			span("s", string(rs[i:j]))
			i = j
			continue
		}
		if unicode.IsDigit(r) && (i == 0 || !isWord(rs[i-1])) {
			j := i
			for j < len(rs) && (isWord(rs[j]) || rs[j] == '.') {
				j++
			}
			span("n", string(rs[i:j]))
			i = j
			continue
		}
		if isWord(r) {
			j := i
			for j < len(rs) && isWord(rs[j]) {
				j++
			}
			w := string(rs[i:j])
			if sx.keywords[w] {
				span("k", w)
			} else {
				out.WriteString(html.EscapeString(w))
			}
			i = j
			continue
		}
		out.WriteString(html.EscapeString(string(r)))
		i++
	}
	return out.String()
}

func lineComment(sx syntax, rest string) bool {
	for _, l := range sx.line {
		if strings.HasPrefix(rest, l) {
			return true
		}
	}
	return false
}

func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }
