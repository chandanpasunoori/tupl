package schema

import "strings"

// Format prints a schema in canonical layout, keeping comments. Operands that
// use a different operator get parentheses, so precedence is always explicit.
func Format(f *File) string {
	var b strings.Builder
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
	var b strings.Builder
	writeExpr(&b, e)
	return b.String()
}

func writeExpr(b *strings.Builder, e Expr) {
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

func writeOperand(b *strings.Builder, e Expr, parens bool) {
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
