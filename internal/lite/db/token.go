package litedb

import (
	"strings"
)

type tokKind uint8

const (
	tEOF tokKind = iota
	tIdent
	tQuoted // "identifier"
	tString
	tNumber
	tOp
	tParam
)

type token struct {
	k     tokKind
	s     string // identifiers in lower case unless quoted, strings unescaped
	pos   int
	end   int
	upper string // of an unquoted identifier
}

func syntaxErr(near string) error {
	if near == "" {
		return pgErr("42601", "syntax error at end of input")
	}
	return pgErr("42601", `syntax error at or near "`+near+`"`)
}

func isIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}, s)
}

var ops = []string{"->>", "#>>", "!~~*", "!~~", "~~*", "~~", "->", "#>", "||", "<>", "!=", "<=", ">=", "::", "@>", "<@", "?|", "?&", "==", "<<", ">>"}

// tokenize splits SQL that is valid for both PostgreSQL and SQLite. Whatever
// the two would read differently (E” strings with escapes) is refused.
func tokenize(sql string) ([]token, error) {
	var out []token
	for i := 0; i < len(sql); {
		c, start := sql[i], i
		switch {
		case c == 0:
			return nil, syntaxErr("\\0")
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			i++
			continue
		case strings.HasPrefix(sql[i:], "--"):
			if j := strings.IndexByte(sql[i:], '\n'); j >= 0 {
				i += j + 1
			} else {
				i = len(sql)
			}
			continue
		case strings.HasPrefix(sql[i:], "/*"):
			j := strings.Index(sql[i+2:], "*/")
			if j < 0 {
				return nil, pgErr("42601", "unterminated /* comment")
			}
			if strings.Contains(sql[i+2:i+2+j], "/*") {
				return nil, pgErr("0A000", "nested comments are not supported")
			}
			i += j + 4
			continue
		case c == '\'' || c == '"':
			var b strings.Builder
			for i++; ; i++ {
				if i >= len(sql) {
					return nil, pgErr("42601", "unterminated quoted string")
				}
				if sql[i] == c {
					if i+1 < len(sql) && sql[i+1] == c {
						i++
					} else {
						break
					}
				}
				b.WriteByte(sql[i])
			}
			i++
			k := tString
			if c == '"' {
				k = tQuoted
			}
			out = append(out, token{k: k, s: b.String(), pos: start, end: i})
			continue
		case (c == 'e' || c == 'E' || c == 'x' || c == 'X' || c == 'b' || c == 'B') && i+1 < len(sql) && sql[i+1] == '\'':
			if c == 'x' || c == 'X' { // a blob literal of SQLite
				j := strings.IndexByte(sql[i+2:], '\'')
				if j < 0 {
					return nil, pgErr("42601", "unterminated quoted string")
				}
				i += j + 3
				out = append(out, token{k: tOp, s: sql[start:i], pos: start, end: i})
				continue
			}
			return nil, pgErr("0A000", "E'' and B'' strings are not supported in SQLite mode")
		case c == '$' && dollarTag(sql[i:]) != "":
			tag := dollarTag(sql[i:])
			j := strings.Index(sql[i+len(tag):], tag)
			if j < 0 {
				return nil, pgErr("42601", "unterminated dollar-quoted string")
			}
			s := sql[i+len(tag) : i+len(tag)+j]
			i += 2*len(tag) + j
			out = append(out, token{k: tString, s: s, pos: start, end: i})
			continue
		case isIdentStart(c):
			for i < len(sql) && (isIdentStart(sql[i]) || sql[i] >= '0' && sql[i] <= '9' || sql[i] == '$') {
				i++
			}
			w := sql[start:i]
			out = append(out, token{k: tIdent, s: asciiLower(w), upper: strings.ToUpper(w), pos: start, end: i})
			continue
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(sql) && sql[i+1] >= '0' && sql[i+1] <= '9':
			for i < len(sql) && (sql[i] >= '0' && sql[i] <= '9' || sql[i] == '.' || sql[i] == '_' ||
				sql[i] >= 'a' && sql[i] <= 'z' || sql[i] >= 'A' && sql[i] <= 'Z' ||
				(sql[i] == '+' || sql[i] == '-') && (sql[i-1] == 'e' || sql[i-1] == 'E')) {
				i++
			}
			out = append(out, token{k: tNumber, s: sql[start:i], pos: start, end: i})
			continue
		case c == '?' || c == ':' && i+1 < len(sql) && isIdentStart(sql[i+1]) || c == '$' || c == '@' && i+1 < len(sql) && isIdentStart(sql[i+1]):
			i++
			for i < len(sql) && (isIdentStart(sql[i]) || sql[i] >= '0' && sql[i] <= '9') {
				i++
			}
			out = append(out, token{k: tParam, s: sql[start:i], pos: start, end: i})
			continue
		case c == '`':
			return nil, syntaxErr("`")
		}
		op := string(c)
		for _, o := range ops {
			if strings.HasPrefix(sql[i:], o) {
				op = o
				break
			}
		}
		i += len(op)
		out = append(out, token{k: tOp, s: op, pos: start, end: i})
	}
	return out, nil
}

func dollarTag(s string) string {
	for i := 1; i < len(s); i++ {
		if s[i] == '$' {
			return s[:i+1]
		}
		if !isIdentStart(s[i]) && !(i > 1 && s[i] >= '0' && s[i] <= '9') {
			return ""
		}
	}
	return ""
}

func (t token) is(word string) bool { return t.k == tIdent && t.s == word }
func (t token) op(s string) bool    { return t.k == tOp && t.s == s }
func (t token) name() bool          { return t.k == tIdent || t.k == tQuoted }

// split cuts a script at its semicolons; those inside a trigger body stay.
func split(toks []token) [][]token {
	var out [][]token
	var cur []token
	trigger, body, cases := false, false, 0
	for _, t := range toks {
		if t.op(";") && !body {
			if len(cur) > 0 {
				out = append(out, cur)
			}
			cur, trigger = nil, false
			continue
		}
		if t.is("trigger") && len(cur) > 0 && cur[0].is("create") && len(cur) <= 2 {
			trigger = true
		}
		if trigger {
			switch {
			case t.is("begin"):
				body = true
			case body && t.is("case"):
				cases++
			case body && t.is("end") && cases > 0:
				cases--
			case body && t.is("end"):
				body = false
			}
		}
		cur = append(cur, t)
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
