package rest

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// PostgREST puts Haskell Parsec error texts into its responses, so this file
// follows Parsec's rules for consumed input, merged errors and labels.

type msgKind uint8

const (
	msgSysUnexpect msgKind = iota
	msgUnexpect
	msgExpect
)

type perrMsg struct {
	kind msgKind
	text string
}

type perr struct {
	pos  int
	msgs []perrMsg
}

type result[T any] struct {
	ok, consumed bool
	val          T
	pos          int
	err          perr
}

type parser[T any] func(in []rune, pos int) result[T]

func mergeErr(a, b perr) perr {
	switch {
	case len(b.msgs) == 0 && len(a.msgs) > 0:
		return a
	case len(a.msgs) == 0 && len(b.msgs) > 0:
		return b
	case a.pos > b.pos:
		return a
	case a.pos < b.pos:
		return b
	case len(b.msgs) == 0:
		return a
	}
	return perr{a.pos, append(append(make([]perrMsg, 0, len(a.msgs)+len(b.msgs)), a.msgs...), b.msgs...)}
}

func pure[T any](v T) parser[T] {
	return func(_ []rune, pos int) result[T] { return result[T]{ok: true, val: v, pos: pos, err: perr{pos: pos}} }
}

func fail[T any]() parser[T] {
	return func(_ []rune, pos int) result[T] { return result[T]{pos: pos, err: perr{pos: pos}} }
}

func bind[A, B any](p parser[A], f func(A) parser[B]) parser[B] {
	return func(in []rune, pos int) result[B] {
		a := p(in, pos)
		if !a.ok {
			return result[B]{consumed: a.consumed, pos: a.pos, err: a.err}
		}
		b := f(a.val)(in, a.pos)
		if !b.consumed {
			b.err = mergeErr(a.err, b.err)
			b.consumed = a.consumed
		}
		return b
	}
}

func then[A, B any](p parser[A], q parser[B]) parser[B] {
	return bind(p, func(A) parser[B] { return q })
}

func skip[A, B any](p parser[A], q parser[B]) parser[A] {
	return bind(p, func(a A) parser[A] { return as(q, a) })
}

func mapP[A, B any](p parser[A], f func(A) B) parser[B] {
	return func(in []rune, pos int) result[B] {
		a := p(in, pos)
		r := result[B]{ok: a.ok, consumed: a.consumed, pos: a.pos, err: a.err}
		if a.ok {
			r.val = f(a.val)
		}
		return r
	}
}

func as[A, B any](p parser[A], v B) parser[B] { return mapP(p, func(A) B { return v }) }

func or[T any](ps ...parser[T]) parser[T] {
	return func(in []rune, pos int) result[T] {
		r := ps[0](in, pos)
		for _, p := range ps[1:] {
			if r.ok || r.consumed {
				return r
			}
			n := p(in, pos)
			if !n.consumed {
				n.err = mergeErr(r.err, n.err)
			}
			r = n
		}
		return r
	}
}

func try[T any](p parser[T]) parser[T] {
	return func(in []rune, pos int) result[T] {
		r := p(in, pos)
		if !r.ok {
			r.consumed = false
		}
		return r
	}
}

func lookAhead[T any](p parser[T]) parser[struct{}] {
	return func(in []rune, pos int) result[struct{}] {
		r := p(in, pos)
		if r.ok {
			return result[struct{}]{ok: true, pos: pos, err: perr{pos: pos}}
		}
		return result[struct{}]{consumed: r.consumed, pos: r.pos, err: r.err}
	}
}

func setExpect(e perr, text string) perr {
	msgs := []perrMsg{{msgExpect, text}}
	for _, m := range e.msgs {
		if m.kind != msgExpect {
			msgs = append(msgs, m)
		}
	}
	return perr{e.pos, msgs}
}

func label[T any](p parser[T], text string) parser[T] {
	return func(in []rune, pos int) result[T] {
		r := p(in, pos)
		if !r.consumed && !(r.ok && len(r.err.msgs) == 0) {
			r.err = setExpect(r.err, text)
		}
		return r
	}
}

func satisfy(f func(rune) bool) parser[rune] {
	return func(in []rune, pos int) result[rune] {
		if pos >= len(in) {
			return result[rune]{pos: pos, err: perr{pos, []perrMsg{{msgSysUnexpect, ""}}}}
		}
		if c := in[pos]; f(c) {
			return result[rune]{ok: true, consumed: true, val: c, pos: pos + 1, err: perr{pos: pos + 1}}
		}
		return result[rune]{pos: pos, err: perr{pos, []perrMsg{{msgSysUnexpect, showString(string(in[pos]))}}}}
	}
}

func char(c rune) parser[rune] {
	return label(satisfy(func(r rune) bool { return r == c }), showString(string(c)))
}

func oneOf(s string) parser[rune] {
	return satisfy(func(r rune) bool { return strings.ContainsRune(s, r) })
}

func noneOf(s string) parser[rune] {
	return satisfy(func(r rune) bool { return !strings.ContainsRune(s, r) })
}

var (
	letter  = label(satisfy(unicode.IsLetter), "letter")
	digit   = label(satisfy(func(r rune) bool { return r >= '0' && r <= '9' }), "digit")
	anyChar = satisfy(func(rune) bool { return true })
)

// str matches a literal; it consumes input as soon as its first rune matches.
func str(s string) parser[string] {
	want := []rune(s)
	return func(in []rune, pos int) result[string] {
		bad := func(i int, text string) result[string] {
			return result[string]{consumed: i > 0, pos: pos, err: perr{pos, []perrMsg{{msgExpect, showString(s)}, {msgSysUnexpect, text}}}}
		}
		for i, c := range want {
			if pos+i >= len(in) {
				return bad(i, "")
			}
			if in[pos+i] != c {
				return bad(i, showString(string(in[pos+i])))
			}
		}
		end := pos + len(want)
		return result[string]{ok: true, consumed: true, val: s, pos: end, err: perr{pos: end}}
	}
}

// many forgets the error of the last match, like Parsec does.
func many[T any](p parser[T]) parser[[]T] { return manyErr(p, false) }

func manyErr[T any](p parser[T], keep bool) parser[[]T] {
	return func(in []rune, pos int) result[[]T] {
		out := result[[]T]{ok: true, pos: pos, err: perr{pos: pos}}
		for {
			r := p(in, out.pos)
			if !r.ok {
				if r.consumed {
					return result[[]T]{consumed: true, pos: r.pos, err: r.err}
				}
				last := out.err
				out.err = r.err
				if keep {
					out.err = mergeErr(last, r.err)
				}
				return out
			}
			out.val, out.pos, out.err, out.consumed = append(out.val, r.val), r.pos, r.err, true
		}
	}
}

func many1[T any](p parser[T]) parser[[]T] {
	rest := many(p)
	return bind(p, func(x T) parser[[]T] {
		return mapP(rest, func(xs []T) []T { return append([]T{x}, xs...) })
	})
}

func sepBy1[T, S any](p parser[T], sep parser[S]) parser[[]T] {
	rest := many(then(sep, p))
	return bind(p, func(x T) parser[[]T] {
		return mapP(rest, func(xs []T) []T { return append([]T{x}, xs...) })
	})
}

func sepBy[T, S any](p parser[T], sep parser[S]) parser[[]T] {
	return or(sepBy1(p, sep), pure[[]T](nil))
}

func between[A, B, T any](open parser[A], close parser[B], p parser[T]) parser[T] {
	return skip(then(open, p), close)
}

func optional[T any](p parser[T]) parser[*T] {
	return or(mapP(p, func(v T) *T { return &v }), pure[*T](nil))
}

func notFollowedBy(p parser[rune]) parser[struct{}] {
	return func(in []rune, pos int) result[struct{}] {
		r := p(in, pos)
		if r.ok {
			return result[struct{}]{pos: pos, err: perr{r.pos, []perrMsg{{msgUnexpect, showChar(r.val)}}}}
		}
		return result[struct{}]{ok: true, pos: pos, err: r.err}
	}
}

var eof = label(func(in []rune, pos int) result[struct{}] {
	if pos < len(in) {
		return result[struct{}]{pos: pos, err: perr{pos, []perrMsg{{msgUnexpect, showChar(in[pos])}}}}
	}
	return result[struct{}]{ok: true, pos: pos, err: perr{pos, []perrMsg{{msgSysUnexpect, ""}}}}
}, "end of input")

func text(p parser[[]rune]) parser[string] {
	return mapP(p, func(r []rune) string { return string(r) })
}

// run parses s; a failure becomes the message and details of PGRST100.
func run[T any](p parser[T], name, s string) (T, *apiError) {
	in := []rune(s)
	r := p(in, 0)
	if r.ok {
		return r.val, nil
	}
	line, col := 1, 1
	for _, c := range in[:min(r.err.pos, len(in))] {
		switch c {
		case '\n':
			line, col = line+1, 1
		case '\t':
			col += 8 - (col-1)%8
		default:
			col++
		}
	}
	return r.val, errQueryParam(fmt.Sprintf("\"%s\" (line %d, column %d)", name, line, col), r.err.String())
}

func (e perr) String() string {
	if len(e.msgs) == 0 {
		return "unknown parse error"
	}
	msgs := append([]perrMsg(nil), e.msgs...)
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].kind < msgs[j].kind })
	var by [3][]string
	sys := ""
	for i, m := range msgs {
		if m.kind == msgSysUnexpect && i == 0 {
			sys = "unexpected " + m.text
			if m.text == "" {
				sys = "unexpected end of input"
			}
		}
		by[m.kind] = append(by[m.kind], m.text)
	}
	var parts []string
	if u := commasOr(by[msgUnexpect]); u != "" {
		parts = append(parts, "unexpected "+u)
	} else if sys != "" {
		parts = append(parts, sys)
	}
	if x := commasOr(by[msgExpect]); x != "" {
		parts = append(parts, "expecting "+x)
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func commasOr(in []string) string {
	var ms []string
	for _, m := range in {
		if m != "" && !slices.Contains(ms, m) {
			ms = append(ms, m)
		}
	}
	if len(ms) < 2 {
		return strings.Join(ms, "")
	}
	return strings.Join(ms[:len(ms)-1], ", ") + " or " + ms[len(ms)-1]
}

// showString and showChar print like Haskell's show.
func showString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	numeric := false
	for _, c := range s {
		if numeric && c >= '0' && c <= '9' {
			b.WriteString(`\&`)
		}
		var e string
		if e, numeric = showRune(c); c == '"' {
			e = `\"`
		}
		b.WriteString(e)
	}
	b.WriteByte('"')
	return b.String()
}

func showChar(c rune) string {
	if c == '\'' {
		return `'\''`
	}
	s, _ := showRune(c)
	return "'" + s + "'"
}

var asciiNames = strings.Fields(`NUL SOH STX ETX EOT ENQ ACK a b t n v f r SO SI DLE DC1 DC2 DC3 DC4 NAK SYN ETB CAN EM SUB ESC FS GS RS US`)

func showRune(c rune) (s string, numeric bool) {
	switch {
	case c == '\\':
		return `\\`, false
	case c < 32:
		return `\` + asciiNames[c], false
	case c == 127:
		return `\DEL`, false
	case c > 127:
		return `\` + strconv.Itoa(int(c)), true
	}
	return string(c), false
}
