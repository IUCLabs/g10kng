package puppetfile

import (
	"fmt"
	"strings"
)

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokNewline
	tokIdent
	tokLabel
	tokString
	tokSymbol
	tokArrow
	tokComma
	tokLParen
	tokRParen
	tokLBrace
	tokRBrace
)

func (k tokenKind) String() string {
	return [...]string{"end of file", "newline", "identifier", "label", "string", "symbol", "'=>'", "','", "'('", "')'", "'{'", "'}'"}[k]
}

type token struct {
	kind tokenKind
	text string
	line int
}

func (t token) describe() string {
	switch t.kind {
	case tokIdent, tokLabel:
		return fmt.Sprintf("%s %q", t.kind, t.text)
	case tokString:
		return fmt.Sprintf("string %q", t.text)
	case tokSymbol:
		return fmt.Sprintf("symbol :%s", t.text)
	}
	return t.kind.String()
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func lex(src string) ([]token, error) {
	var toks []token
	line := 1
	i := 0
	emit := func(k tokenKind, text string) { toks = append(toks, token{k, text, line}) }
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '\n':
			emit(tokNewline, "")
			line++
			i++
		case c == '#':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '\\' && i+1 < len(src) && src[i+1] == '\n':
			line++
			i += 2
		case c == '\'' || c == '"':
			s, n, err := lexString(src[i:], line)
			if err != nil {
				return nil, err
			}
			emit(tokString, s)
			line += strings.Count(src[i:i+n], "\n")
			i += n
		case c == ':' && i+1 < len(src) && isIdentStart(src[i+1]):
			j := i + 1
			for j < len(src) && isIdentChar(src[j]) {
				j++
			}
			emit(tokSymbol, src[i+1:j])
			i = j
		case isIdentStart(c):
			j := i
			for j < len(src) && isIdentChar(src[j]) {
				j++
			}
			if j < len(src) && src[j] == ':' && (j+1 >= len(src) || src[j+1] != ':') {
				emit(tokLabel, src[i:j])
				i = j + 1
				continue
			}
			emit(tokIdent, src[i:j])
			i = j
		case c == '=' && i+1 < len(src) && src[i+1] == '>':
			emit(tokArrow, "")
			i += 2
		case c == ',':
			emit(tokComma, "")
			i++
		case c == '(':
			emit(tokLParen, "")
			i++
		case c == ')':
			emit(tokRParen, "")
			i++
		case c == '{':
			emit(tokLBrace, "")
			i++
		case c == '}':
			emit(tokRBrace, "")
			i++
		default:
			return nil, &Error{Line: line, Msg: fmt.Sprintf("unexpected character %q", c)}
		}
	}
	emit(tokEOF, "")
	return toks, nil
}

// lexString reads a Ruby string literal at the start of s. Double-quoted
// interpolation is rejected rather than silently taken literally.
func lexString(s string, line int) (string, int, error) {
	quote := s[0]
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c == quote:
			return b.String(), i + 1, nil
		case c == '\\' && i+1 < len(s):
			next := s[i+1]
			switch {
			case next == '\\' || next == quote:
				b.WriteByte(next)
			case quote == '"' && next == 'n':
				b.WriteByte('\n')
			case quote == '"' && next == 't':
				b.WriteByte('\t')
			case quote == '"':
				return "", 0, &Error{Line: line, Msg: fmt.Sprintf("unsupported escape \\%c in string", next)}
			default:
				b.WriteByte(c)
				b.WriteByte(next)
			}
			i++
		case quote == '"' && c == '#' && i+1 < len(s) && s[i+1] == '{':
			return "", 0, &Error{Line: line, Msg: "string interpolation is not supported"}
		default:
			if c == '\n' {
				line++
			}
			b.WriteByte(c)
		}
	}
	return "", 0, &Error{Line: line, Msg: "unterminated string"}
}
