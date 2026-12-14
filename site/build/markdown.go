package main

import (
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
)

// The markdown the repo's docs use, and no more: headings, paragraphs,
// fenced code, tables, nested lists, block quotes, rules, and inline code,
// emphasis and links. Everything is escaped; nothing passes through as HTML.

// Heading is a heading of a page, for its table of contents.
type Heading struct {
	Level int
	ID    string
	Text  string
}

// Page is a converted markdown file.
type Page struct {
	Title    string
	HTML     string
	Headings []Heading
	Links    []string // every link target, as written
}

type converter struct {
	lines []string
	i     int
	out   strings.Builder
	page  *Page
	ids   map[string]int
	// link rewrites a link target; "" drops the link and keeps its text.
	link func(string) string
}

// Convert turns markdown into HTML. link rewrites each link's target.
func Convert(src string, link func(string) string) *Page {
	// The converter marks cut-out spans with these bytes; text has no use
	// for them.
	src = strings.NewReplacer("\x00", "", "\x01", "").Replace(src)
	c := &converter{lines: strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n"), page: &Page{}, ids: map[string]int{}, link: link}
	c.blocks(0)
	c.page.HTML = c.out.String()
	return c.page
}

var (
	headingRe = regexp.MustCompile(`^(#{1,6})\s+(.*?)\s*#*\s*$`)
	fenceRe   = regexp.MustCompile("^(\\s*)(```|~~~)\\s*([\\w+-]*)")
	listRe    = regexp.MustCompile(`^(\s*)([-*+]|\d+[.)])\s+(.*)$`)
	ruleRe    = regexp.MustCompile(`^\s*(?:(?:-\s*){3,}|(?:\*\s*){3,}|(?:_\s*){3,})$`)
	orderedRe = regexp.MustCompile(`^\d`)
	tableSep  = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$`)
)

func indent(s string) int {
	n := 0
	for _, r := range s {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }

// blocks converts lines until one is indented less than min.
func (c *converter) blocks(min int) {
	for c.i < len(c.lines) {
		line := c.lines[c.i]
		if blank(line) {
			c.i++
			continue
		}
		if indent(line) < min {
			return
		}
		switch {
		case fenceRe.MatchString(line):
			c.fence()
		case headingRe.MatchString(strings.TrimSpace(line)):
			c.heading(strings.TrimSpace(line))
		case ruleRe.MatchString(line):
			c.out.WriteString("<hr>\n")
			c.i++
		case listRe.MatchString(line):
			c.list(indent(line))
		case strings.HasPrefix(strings.TrimSpace(line), ">"):
			c.quote()
		case strings.Contains(line, "|") && c.i+1 < len(c.lines) && tableSep.MatchString(c.lines[c.i+1]):
			c.table()
		default:
			c.paragraph(min)
		}
	}
}

func (c *converter) fence() {
	m := fenceRe.FindStringSubmatch(c.lines[c.i])
	pad, mark, lang := len(m[1]), m[2], m[3]
	c.i++
	var code []string
	for c.i < len(c.lines) && !strings.HasPrefix(strings.TrimSpace(c.lines[c.i]), mark) {
		l := c.lines[c.i]
		if indent(l) >= pad && len(l) >= pad {
			l = l[min(pad, len(l)):]
		}
		code = append(code, l)
		c.i++
	}
	c.i++
	fmt.Fprintf(&c.out, "<pre class=\"code\"%s><code>%s</code></pre>\n", langAttr(lang), Highlight(lang, strings.Join(code, "\n")))
}

func langAttr(lang string) string {
	if lang == "" {
		return ""
	}
	return fmt.Sprintf(" data-lang=\"%s\"", html.EscapeString(lang))
}

func (c *converter) heading(line string) {
	m := headingRe.FindStringSubmatch(line)
	level, text := len(m[1]), m[2]
	c.i++
	id := c.slug(text)
	if level == 1 && c.page.Title == "" {
		c.page.Title = plain(text)
	}
	c.page.Headings = append(c.page.Headings, Heading{Level: level, ID: id, Text: plain(text)})
	fmt.Fprintf(&c.out, "<h%d id=\"%s\">%s</h%d>\n", level, id, c.inline(text), level)
}

var slugDrop = regexp.MustCompile(`[^a-z0-9]+`)

func (c *converter) slug(text string) string {
	s := strings.Trim(slugDrop.ReplaceAllString(strings.ToLower(plain(text)), "-"), "-")
	if s == "" {
		s = "section"
	}
	c.ids[s]++
	if n := c.ids[s]; n > 1 {
		s = fmt.Sprintf("%s-%d", s, n)
	}
	return s
}

func (c *converter) list(base int) {
	ordered := orderedRe.MatchString(strings.TrimSpace(c.lines[c.i]))
	tag := "ul"
	if ordered {
		tag = "ol"
	}
	fmt.Fprintf(&c.out, "<%s>\n", tag)
	for c.i < len(c.lines) {
		line := c.lines[c.i]
		if blank(line) {
			// A blank line ends the list unless the next line goes on with it.
			j := c.i + 1
			for j < len(c.lines) && blank(c.lines[j]) {
				j++
			}
			if j < len(c.lines) && indent(c.lines[j]) >= base && listRe.MatchString(c.lines[j]) &&
				(indent(c.lines[j]) > base || orderedRe.MatchString(strings.TrimSpace(c.lines[j])) == ordered) {
				c.i = j
				continue
			}
			break
		}
		m := listRe.FindStringSubmatch(line)
		if m == nil || indent(line) != base || orderedRe.MatchString(m[2]) != ordered {
			break
		}
		c.i++
		item := []string{m[3]}
		inner := base + len(m[2]) + 1
		// The item's own text: lines that go on without starting a block.
		for c.i < len(c.lines) && !blank(c.lines[c.i]) && !listRe.MatchString(c.lines[c.i]) && !fenceRe.MatchString(c.lines[c.i]) {
			item = append(item, strings.TrimSpace(c.lines[c.i]))
			c.i++
		}
		c.out.WriteString("<li>")
		c.out.WriteString(c.inline(strings.Join(item, " ")))
		// What's nested under it: lists, code, more paragraphs.
		if c.i < len(c.lines) && !blank(c.lines[c.i]) && indent(c.lines[c.i]) > base {
			c.out.WriteString("\n")
			c.blocks(min(inner, indent(c.lines[c.i])))
		}
		c.out.WriteString("</li>\n")
	}
	fmt.Fprintf(&c.out, "</%s>\n", tag)
}

func (c *converter) quote() {
	var inner []string
	for c.i < len(c.lines) && strings.HasPrefix(strings.TrimSpace(c.lines[c.i]), ">") {
		inner = append(inner, strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(c.lines[c.i]), ">"), " "))
		c.i++
	}
	q := Convert(strings.Join(inner, "\n"), c.link)
	c.page.Links = append(c.page.Links, q.Links...)
	fmt.Fprintf(&c.out, "<blockquote>\n%s</blockquote>\n", q.HTML)
}

func cells(line string) []string {
	t := strings.TrimSpace(line)
	t = strings.TrimPrefix(t, "|")
	t = strings.TrimSuffix(t, "|")
	// A | inside `code` belongs to the code.
	var out []string
	var cur strings.Builder
	code := false
	for _, r := range t {
		switch {
		case r == '`':
			code = !code
			cur.WriteRune(r)
		case r == '|' && !code:
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	return append(out, strings.TrimSpace(cur.String()))
}

func (c *converter) table() {
	head := cells(c.lines[c.i])
	var aligns []string
	for _, s := range cells(c.lines[c.i+1]) {
		switch {
		case strings.HasPrefix(s, ":") && strings.HasSuffix(s, ":"):
			aligns = append(aligns, "center")
		case strings.HasSuffix(s, ":"):
			aligns = append(aligns, "right")
		default:
			aligns = append(aligns, "")
		}
	}
	c.i += 2
	align := func(i int) string {
		if i < len(aligns) && aligns[i] != "" {
			return fmt.Sprintf(" class=\"%s\"", aligns[i])
		}
		return ""
	}
	c.out.WriteString("<div class=\"table\"><table>\n<thead><tr>")
	for i, h := range head {
		fmt.Fprintf(&c.out, "<th%s>%s</th>", align(i), c.inline(h))
	}
	c.out.WriteString("</tr></thead>\n<tbody>\n")
	for c.i < len(c.lines) && strings.Contains(c.lines[c.i], "|") && !blank(c.lines[c.i]) {
		c.out.WriteString("<tr>")
		for i, d := range cells(c.lines[c.i]) {
			fmt.Fprintf(&c.out, "<td%s>%s</td>", align(i), c.inline(d))
		}
		c.out.WriteString("</tr>\n")
		c.i++
	}
	c.out.WriteString("</tbody>\n</table></div>\n")
}

func (c *converter) paragraph(min int) {
	var text []string
	for c.i < len(c.lines) {
		l := c.lines[c.i]
		if blank(l) || indent(l) < min || fenceRe.MatchString(l) || headingRe.MatchString(strings.TrimSpace(l)) ||
			listRe.MatchString(l) || strings.HasPrefix(strings.TrimSpace(l), ">") ||
			(strings.Contains(l, "|") && c.i+1 < len(c.lines) && tableSep.MatchString(c.lines[c.i+1])) {
			break
		}
		text = append(text, strings.TrimSpace(l))
		c.i++
	}
	if len(text) == 0 {
		// Nothing a paragraph can take: skip the line rather than loop.
		c.i++
		return
	}
	fmt.Fprintf(&c.out, "<p>%s</p>\n", c.inline(strings.Join(text, " ")))
}

var (
	codeSpan = regexp.MustCompile("`([^`]+)`")
	linkRe   = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	strongRe = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	emRe     = regexp.MustCompile(`(^|[^\w*])[*_]([^*_\s][^*_]*?)[*_]([^\w*]|$)`)
	codeMark = regexp.MustCompile("\x00(\\d+)\x00")
	linkMark = regexp.MustCompile("\x01(\\d+)\x01")
)

// plain is text without markdown, for titles and ids.
func plain(s string) string {
	s = linkRe.ReplaceAllString(s, "$1")
	s = strings.NewReplacer("`", "", "**", "", "*", "").Replace(s)
	return s
}

// inline converts inline markdown in one block's text. Code spans are cut
// out first, so nothing inside them is read as markdown.
func (c *converter) inline(s string) string {
	var codes []string
	s = codeSpan.ReplaceAllStringFunc(s, func(m string) string {
		codes = append(codes, html.EscapeString(m[1:len(m)-1]))
		return fmt.Sprintf("\x00%d\x00", len(codes)-1)
	})
	type link struct{ text, href string }
	var links []link
	s = linkRe.ReplaceAllStringFunc(s, func(m string) string {
		p := linkRe.FindStringSubmatch(m)
		c.page.Links = append(c.page.Links, p[2])
		links = append(links, link{p[1], c.link(p[2])})
		return fmt.Sprintf("\x01%d\x01", len(links)-1)
	})
	s = emphasis(s)
	// Put the links back, then the code, which may be in a link's text.
	s = linkMark.ReplaceAllStringFunc(s, func(m string) string {
		i, _ := strconv.Atoi(linkMark.FindStringSubmatch(m)[1])
		l := links[i]
		if l.href == "" {
			return emphasis(l.text)
		}
		return fmt.Sprintf("<a href=\"%s\">%s</a>", html.EscapeString(l.href), emphasis(l.text))
	})
	return codeMark.ReplaceAllStringFunc(s, func(m string) string {
		i, _ := strconv.Atoi(codeMark.FindStringSubmatch(m)[1])
		return "<code>" + codes[i] + "</code>"
	})
}

// emphasis escapes text and marks its strong and emphasised spans.
func emphasis(s string) string {
	s = html.EscapeString(s)
	s = strongRe.ReplaceAllString(s, "<strong>$1</strong>")
	return emRe.ReplaceAllString(s, "$1<em>$2</em>$3")
}
