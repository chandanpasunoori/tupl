package schema

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

type tokKind int

const (
	tEOF tokKind = iota
	tIdent
	tKeyword
	tPunct
	// tCEL is a caveat's expression, kept as written for the CEL compiler.
	tCEL
)

type token struct {
	kind tokKind
	text string
	pos  Pos
	end  int // byte offset just past the token
	off  int
}

type comment struct {
	text    string
	pos     Pos
	off     int
	endLine int
}

var keywords = map[string]bool{
	"definition": true,
	"relation":   true,
	"permission": true,
	"nil":        true,
	"caveat":     true,
	"with":       true,
	"use":        true,
	"import":     true,
	"partial":    true,
}

type lexer struct {
	src      string
	off      int
	line     int
	col      int
	toks     []token
	comments []comment
	depth    int // of open parentheses
	// caveat tracks "caveat name(params) {": 1 after the keyword, 2 in the
	// parameters, 3 after them, when the next "{" starts a CEL expression.
	caveat int
}

// lex splits src into tokens and comments. On an error it still returns the
// tokens before it, ended by an EOF token at the error.
func lex(src string) ([]token, []comment, *Error) {
	l := &lexer{src: src, line: 1, col: 1}
	toks, comments, err := l.run()
	if err != nil {
		l.toks = append(l.toks, token{kind: tEOF, pos: err.Pos, off: l.off, end: l.off})
		return l.toks, l.comments, err
	}
	return toks, comments, nil
}

func (l *lexer) run() ([]token, []comment, *Error) {
	src := l.src
	for {
		l.skipSpace()
		if l.off >= len(src) {
			l.toks = append(l.toks, token{kind: tEOF, pos: l.pos(), off: l.off, end: l.off})
			return l.toks, l.comments, nil
		}
		start, pos := l.off, l.pos()
		c := src[l.off]
		switch {
		case c == '/' && l.peek(1) == '/':
			for l.off < len(src) && src[l.off] != '\n' {
				l.advance()
			}
			text := strings.TrimRight(src[start:l.off], " \t\r")
			l.comments = append(l.comments, comment{text: text, pos: pos, off: start, endLine: pos.Line})
		case c == '/' && l.peek(1) == '*':
			l.advance()
			l.advance()
			for {
				if l.off >= len(src) {
					return nil, nil, &Error{Pos: pos, Msg: "unterminated /* comment"}
				}
				if src[l.off] == '*' && l.peek(1) == '/' {
					l.advance()
					l.advance()
					break
				}
				l.advance()
			}
			l.comments = append(l.comments, comment{text: src[start:l.off], pos: pos, off: start, endLine: l.line})
		case isLetter(c) || c == '_':
			for l.off < len(src) && (isLetter(src[l.off]) || isDigit(src[l.off]) || src[l.off] == '_' ||
				(src[l.off] == '/' && l.off+1 < len(src) && isLetter(src[l.off+1]))) {
				l.advance()
			}
			text := src[start:l.off]
			kind := tIdent
			if keywords[text] {
				kind = tKeyword
			}
			l.toks = append(l.toks, token{kind: kind, text: text, pos: pos, off: start, end: l.off})
			if text == "caveat" {
				l.caveat = 1
			}
		case c == '-' && l.peek(1) == '>':
			l.advance()
			l.advance()
			l.toks = append(l.toks, token{kind: tPunct, text: "->", pos: pos, off: start, end: l.off})
		case strings.IndexByte("{}()|:#*+&-=.,;/<>[]", c) >= 0:
			// Stop at a parenthesis too deep, before lexing the rest: the
			// parser then can't recurse past the limit, and a schema of
			// nothing but "(" costs no more than the limit's worth of tokens.
			if c == '(' {
				if l.depth++; l.depth > MaxExprDepth {
					return nil, nil, &Error{Pos: pos, Msg: fmt.Sprintf("the expression nests parentheses more than %d deep", MaxExprDepth)}
				}
			} else if c == ')' && l.depth > 0 {
				l.depth--
			}
			l.advance()
			l.toks = append(l.toks, token{kind: tPunct, text: string(c), pos: pos, off: start, end: l.off})
			switch {
			case c == '(' && l.caveat == 1:
				l.caveat = 2
			case c == ')' && l.caveat == 2:
				l.caveat = 3
			case c == '{' && l.caveat == 3:
				l.caveat = 0
				if err := l.celBody(); err != nil {
					return nil, nil, err
				}
			}
		default:
			r, _ := utf8.DecodeRuneInString(src[l.off:])
			if isDigit(c) {
				return nil, nil, &Error{Pos: pos, Msg: "names must start with a letter"}
			}
			return nil, nil, &Error{Pos: pos, Msg: fmt.Sprintf("unexpected character %q", r)}
		}
	}
}

// celBody reads a caveat's CEL expression up to the "}" that closes it,
// skipping braces in its own map literals and in strings, and leaves that
// "}" to be lexed next.
func (l *lexer) celBody() *Error {
	start, pos := l.off, l.pos()
	depth := 0
	for l.off < len(l.src) {
		switch c := l.src[l.off]; c {
		case '"', '\'':
			if err := l.celString(); err != nil {
				return err
			}
			continue
		case '{':
			depth++
		case '}':
			if depth == 0 {
				l.toks = append(l.toks, token{kind: tCEL, text: l.src[start:l.off], pos: pos, off: start, end: l.off})
				return nil
			}
			depth--
		}
		l.advance()
	}
	return &Error{Pos: pos, Msg: "the caveat's expression is missing its closing \"}\""}
}

// celString skips a CEL string: quoted with ' or ", or tripled, with
// backslash escapes.
func (l *lexer) celString() *Error {
	pos, q := l.pos(), l.src[l.off]
	end := string(q)
	if strings.HasPrefix(l.src[l.off:], strings.Repeat(end, 3)) {
		end = strings.Repeat(end, 3)
	}
	for range len(end) {
		l.advance()
	}
	for l.off < len(l.src) {
		switch {
		case l.src[l.off] == '\\':
			l.advance()
			if l.off < len(l.src) {
				l.advance()
			}
			continue
		case strings.HasPrefix(l.src[l.off:], end):
			for range len(end) {
				l.advance()
			}
			return nil
		case len(end) == 1 && l.src[l.off] == '\n':
			return &Error{Pos: pos, Msg: "unterminated string in the caveat's expression"}
		}
		l.advance()
	}
	return &Error{Pos: pos, Msg: "unterminated string in the caveat's expression"}
}

func (l *lexer) pos() Pos { return Pos{Line: l.line, Col: l.col} }

func (l *lexer) peek(n int) byte {
	if l.off+n < len(l.src) {
		return l.src[l.off+n]
	}
	return 0
}

func (l *lexer) advance() {
	if l.src[l.off] == '\n' {
		l.off++
		l.line++
		l.col = 1
		return
	}
	_, size := utf8.DecodeRuneInString(l.src[l.off:])
	l.off += size
	l.col++
}

func (l *lexer) skipSpace() {
	for l.off < len(l.src) {
		switch l.src[l.off] {
		case ' ', '\t', '\r', '\n':
			l.advance()
		default:
			return
		}
	}
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }
