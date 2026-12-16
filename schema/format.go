package schema

import (
	"strings"
	"unicode/utf8"
)

// Format prints a schema in canonical layout, keeping comments. Operands that
// use a different operator get parentheses, so precedence is always explicit.
func Format(f *File) string {
	var b strings.Builder
	if f.UseExpiration {
		b.WriteString("use expiration\n\n")
	}
	for i, c := range f.Caveats {
		if i > 0 {
			b.WriteString("\n")
		}
		writeComments(&b, c.Comments, "")
		params := make([]string, len(c.Params))
		for j, p := range c.Params {
			params[j] = p.Name + " " + p.Type.String()
		}
		b.WriteString("caveat " + c.Name + "(" + strings.Join(params, ", ") + ") {\n")
		for _, line := range strings.Split(dedent(c.Expr), "\n") {
			if strings.TrimSpace(line) == "" {
				b.WriteString("\n")
				continue
			}
			b.WriteString("\t" + line + "\n")
		}
		b.WriteString("}\n")
	}
	if len(f.Caveats) > 0 && len(f.Definitions) > 0 {
		b.WriteString("\n")
	}
	for i, d := range f.Definitions {
		if i > 0 {
			b.WriteString("\n")
		}
		writeComments(&b, d.Comments, "")
		b.WriteString("definition " + d.Name + " {")
		if len(d.Members) > 0 || len(d.End) > 0 {
			b.WriteString("\n")
			for _, m := range d.Members {
				writeComments(&b, m.Comments, "\t")
				b.WriteString("\t" + FormatMember(m))
				writeTrailing(&b, m.Trailing)
				b.WriteString("\n")
			}
			writeComments(&b, d.End, "\t")
		}
		b.WriteString("}")
		writeTrailing(&b, d.Trailing)
		b.WriteString("\n")
	}
	writeComments(&b, f.EndComments, "")
	return b.String()
}

// FormatMember prints a relation or permission without comments.
func FormatMember(m *Member) string {
	if m.Kind == Relation {
		types := make([]string, len(m.Types))
		for i, t := range m.Types {
			types[i] = t.String()
		}
		return "relation " + m.Name + ": " + strings.Join(types, " | ")
	}
	return "permission " + m.Name + " = " + FormatExpr(m.Expr)
}

// FormatExpr prints a permission expression.
func FormatExpr(e Expr) string {
	var w exprWriter
	writeExpr(&w, e)
	return w.b.String()
}

// FormatExprShort is FormatExpr cut to at most max bytes, with "…" for the
// rest. It stops writing once it has enough, so a long expression costs no
// more than a short one.
func FormatExprShort(e Expr, max int) string {
	w := exprWriter{max: max}
	writeExpr(&w, e)
	s := w.b.String()
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// exprWriter writes an expression, and with max set stops once it holds
// more than max bytes.
type exprWriter struct {
	b   strings.Builder
	max int
}

func (w *exprWriter) WriteString(s string) {
	if !w.full() {
		w.b.WriteString(s)
	}
}

func (w *exprWriter) full() bool { return w.max > 0 && w.b.Len() > w.max }

func writeExpr(b *exprWriter, e Expr) {
	if b.full() {
		return
	}
	switch e := e.(type) {
	case *Union:
		for i, x := range e.Items {
			if i > 0 {
				b.WriteString(" + ")
			}
			writeOperand(b, x, isBinary(x) && !sameOp(e, x))
		}
	case *Intersect:
		for i, x := range e.Items {
			if i > 0 {
				b.WriteString(" & ")
			}
			writeOperand(b, x, isBinary(x) && !sameOp(e, x))
		}
	case *Exclude:
		writeOperand(b, e.Base, isBinary(e.Base) && !sameOp(e, e.Base))
		b.WriteString(" - ")
		writeOperand(b, e.Sub, isBinary(e.Sub))
	case *Ref:
		b.WriteString(e.Name)
	case *Arrow:
		b.WriteString(e.Left)
		b.WriteString("->")
		b.WriteString(e.Right)
	case *Nil:
		b.WriteString("nil")
	}
}

func writeOperand(b *exprWriter, e Expr, parens bool) {
	if parens {
		b.WriteString("(")
	}
	writeExpr(b, e)
	if parens {
		b.WriteString(")")
	}
}

func writeComments(b *strings.Builder, cs []string, indent string) {
	for _, c := range cs {
		if c == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString(indent + c + "\n")
	}
}

func writeTrailing(b *strings.Builder, cs []string) {
	for _, c := range cs {
		b.WriteString(" " + c)
	}
}

// dedent removes the indentation that a trimmed multi-line expression's
// later lines share, so that formatting is stable.
func dedent(expr string) string {
	lines := strings.Split(expr, "\n")
	common := -1
	for _, l := range lines[1:] {
		if strings.TrimSpace(l) == "" {
			continue
		}
		n := len(l) - len(strings.TrimLeft(l, " \t"))
		if common < 0 || n < common {
			common = n
		}
	}
	for i := 1; i < len(lines) && common > 0; i++ {
		if len(lines[i]) >= common {
			lines[i] = lines[i][common:]
		} else {
			lines[i] = strings.TrimLeft(lines[i], " \t")
		}
	}
	return strings.Join(lines, "\n")
}
