package migrate

import (
	"regexp"
	"strings"
)

func identChar(c byte) bool {
	return c >= 0x80 || c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func space(c byte) bool { return strings.IndexByte(" \t\n\r\f\v", c) >= 0 }

// skipComment returns the end of the comment that starts at i, or i.
func skipComment(s string, i int) int {
	if strings.HasPrefix(s[i:], "--") {
		if n := strings.IndexAny(s[i:], "\n\r"); n >= 0 {
			return i + n + 1
		}
		return len(s)
	}
	if !strings.HasPrefix(s[i:], "/*") {
		return i
	}
	depth := 1
	for i += 2; i < len(s) && depth > 0; {
		switch {
		case strings.HasPrefix(s[i:], "/*"):
			depth, i = depth+1, i+2
		case strings.HasPrefix(s[i:], "*/"):
			depth, i = depth-1, i+2
		default:
			i++
		}
	}
	return i
}

func skipBlank(s string, i int) int {
	for i < len(s) {
		if space(s[i]) {
			i++
		} else if n := skipComment(s, i); n > i {
			i = n
		} else {
			break
		}
	}
	return i
}

func skipQuoted(s string, i int, backslash bool) int {
	q := s[i]
	for i++; i < len(s); i++ {
		if backslash && s[i] == '\\' {
			i++
		} else if s[i] == q {
			if i+1 < len(s) && s[i+1] == q {
				i++
				continue
			}
			if !backslash {
				return i + 1
			}
			// A quote on the next line continues an escape string.
			if n := skipBlank(s, i+1); n < len(s) && s[n] == '\'' && strings.ContainsAny(s[i:n], "\n\r") {
				i = n
				continue
			}
			return i + 1
		}
	}
	return len(s)
}

func word(s string, i int, w string) bool {
	return len(s) >= i+len(w) && strings.EqualFold(s[i:i+len(w)], w) &&
		(i == 0 || !identChar(s[i-1])) && (i+len(w) == len(s) || !identChar(s[i+len(w)]))
}

// Split cuts a script into statements the way the Supabase CLI does, so that
// the recorded history is the same whichever tool applied a migration.
func Split(s string) []string {
	var out []string
	emit := func(t string) {
		if t = strings.Trim(strings.TrimSpace(strings.TrimRight(t, ";")), "\ufeff \t\r\n\f\v"); t != "" {
			out = append(out, t)
		}
	}
	start, depth, atomic, first := 0, 0, false, false
	for i := 0; i < len(s); {
		c := s[i]
		if n := skipComment(s, i); n > i {
			i = n
			continue
		}
		if space(c) {
			i++
			continue
		}
		wasFirst := first
		first = false
		switch {
		case c == '\'':
			e := i > 0 && (s[i-1] == 'e' || s[i-1] == 'E') && (i == 1 || !identChar(s[i-2]))
			i = skipQuoted(s, i, e)
		case c == '"':
			i = skipQuoted(s, i, false)
		case c == '\\':
			i += 2
		case c == '$' && (i == 0 || !identChar(s[i-1])):
			n := i + 1
			for n < len(s) && identChar(s[n]) && s[n] != '$' {
				n++
			}
			if n == len(s) || s[n] != '$' {
				i = n
				break
			}
			tag := s[i : n+1]
			if e := strings.Index(s[n+1:], tag); e >= 0 {
				i = n + 1 + e + len(tag)
			} else {
				i = len(s)
			}
		case c == '(':
			depth, i = depth+1, i+1
		case c == ')':
			depth, i = max(depth-1, 0), i+1
		case c == ';' && depth == 0 && !atomic:
			i++
			emit(s[start:i])
			start = i
		case c == ';':
			first, i = atomic && depth == 0, i+1
		case !atomic && depth == 0 && word(s, i, "begin"):
			i += 5
			if n := skipBlank(s, i); n > i && word(s, n, "atomic") {
				atomic, first, i = true, true, n+6
			}
		case atomic && wasFirst && word(s, i, "end"):
			atomic, i = false, i+3
		case identChar(c):
			for i++; i < len(s) && identChar(s[i]); i++ {
			}
		default:
			i++
		}
	}
	emit(s[min(start, len(s)):])
	return out
}

func head(s string) string { return strings.ToUpper(strings.TrimPrefix(s[skipBlank(s, 0):], "\ufeff")) }

var (
	alone = regexp.MustCompile(`^(?:CREATE\s+(?:UNIQUE\s+)?INDEX\s+CONCURRENTLY(?:\s|$)|DROP\s+INDEX\s+CONCURRENTLY(?:\s|$)|REINDEX(?:\s|\().*\sCONCURRENTLY(?:\s|$)|VACUUM(?:\s|\(|$)|ALTER\s+SYSTEM(?:\s|$)|CLUSTER(?:\s|$))`)
	ownTx = regexp.MustCompile(`^(?:BEGIN|START\s+TRANSACTION|COMMIT|END|ABORT|PREPARE\s+TRANSACTION|ROLLBACK)(?:\s|$)`)
	undo  = regexp.MustCompile(`^ROLLBACK\s+(?:(?:WORK|TRANSACTION)\s+)?TO\s`)
)

func outsideTx(stmt string) bool { return alone.MatchString(head(stmt)) }
func controlsTx(stmt string) bool {
	h := head(stmt)
	return ownTx.MatchString(h) && !undo.MatchString(h)
}
