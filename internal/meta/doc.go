package meta

import (
	"bytes"
	"strings"

	"golang.org/x/text/width"
)

// A small version of the layout algorithm Prettier and oxfmt share: a group is
// printed on one line when it fits, otherwise its lines break.

type (
	doc    any // string, concat, *group, nest, line or ifBreak
	concat []doc
	group  struct {
		body   doc
		broken bool
	}
	nest struct {
		n    int
		body doc
	}
	line struct {
		flat string
		hard bool
	}
	ifBreak struct{ broken, flat doc }
)

var (
	space = line{flat: " "}
	soft  = line{}
	hard  = line{hard: true}
)

func newGroup(broken bool, body ...doc) *group {
	return &group{concat(body), broken || breaks(concat(body))}
}

// breaks finds the hard lines that force the groups around them open.
func breaks(d doc) bool {
	switch x := d.(type) {
	case concat:
		for _, e := range x {
			if breaks(e) {
				return true
			}
		}
	case *group:
		return x.broken
	case nest:
		return breaks(x.body)
	case line:
		return x.hard
	}
	return false
}

func join(sep doc, items []doc) concat {
	var out concat
	for i, d := range items {
		if i > 0 {
			out = append(out, sep)
		}
		out = append(out, d)
	}
	return out
}

type command struct {
	indent int
	open   bool
	d      doc
}

func printDoc(d doc, limit int) string {
	var out []byte
	at := 0
	stack := []command{{0, true, d}}
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch x := c.d.(type) {
		case string:
			out = append(out, x...)
			at += textWidth(x)
		case concat:
			for i := len(x) - 1; i >= 0; i-- {
				stack = append(stack, command{c.indent, c.open, x[i]})
			}
		case nest:
			stack = append(stack, command{c.indent + x.n, c.open, x.body})
		case *group:
			next := command{c.indent, false, x.body}
			if x.broken || c.open && !fits(next, stack, limit-at) {
				next.open = true
			}
			stack = append(stack, next)
		case ifBreak:
			if c.open {
				stack = append(stack, command{c.indent, true, x.broken})
			} else {
				stack = append(stack, command{c.indent, false, x.flat})
			}
		case line:
			if c.open || x.hard {
				out = append(bytes.TrimRight(out, " "), "\n"+strings.Repeat(" ", c.indent)...)
				at = c.indent
			} else {
				out = append(out, x.flat...)
				at += len(x.flat)
			}
		}
	}
	return string(out)
}

// fits tells whether next and what follows it up to the first line break have
// room.
func fits(next command, rest []command, room int) bool {
	stack := []command{next}
	for room >= 0 {
		if len(stack) == 0 {
			if len(rest) == 0 {
				return true
			}
			stack, rest = append(stack, rest[len(rest)-1]), rest[:len(rest)-1]
		}
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch x := c.d.(type) {
		case string:
			room -= textWidth(x)
		case concat:
			for i := len(x) - 1; i >= 0; i-- {
				stack = append(stack, command{0, c.open, x[i]})
			}
		case nest:
			stack = append(stack, command{0, c.open, x.body})
		case *group:
			stack = append(stack, command{0, c.open || x.broken, x.body})
		case ifBreak:
			if c.open {
				stack = append(stack, command{0, true, x.broken})
			} else {
				stack = append(stack, command{0, false, x.flat})
			}
		case line:
			if c.open || x.hard {
				return true
			}
			room -= len(x.flat)
		}
	}
	return false
}

func textWidth(s string) int {
	n := 0
	for _, r := range s {
		n++
		if k := width.LookupRune(r).Kind(); k == width.EastAsianWide || k == width.EastAsianFullwidth {
			n++
		}
	}
	return n
}
