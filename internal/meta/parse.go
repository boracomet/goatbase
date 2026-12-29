package meta

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// parse is JSON.parse with V8's error messages.
func parse(src []byte) (v any, err error) {
	defer func() {
		switch e := recover().(type) {
		case nil:
		case syntaxError:
			v, err = nil, e
		default:
			panic(e)
		}
	}()
	p := &parser{src: src}
	v = p.value()
	if p.peek() != 0 || p.at < len(src) {
		p.failAt("Unexpected non-whitespace character after JSON")
	}
	return v, nil
}

type syntaxError string

func (e syntaxError) Error() string { return string(e) }

type parser struct {
	src []byte
	at  int
}

// peek skips white space and returns the next byte, 0 at the end.
func (p *parser) peek() byte {
	for p.at < len(p.src) && bytes.IndexByte([]byte(" \t\r\n"), p.src[p.at]) >= 0 {
		p.at++
	}
	return p.char()
}

func (p *parser) char() byte {
	if p.at < len(p.src) {
		return p.src[p.at]
	}
	return 0
}

// take reads the byte c if it comes next.
func (p *parser) take(c byte) bool {
	if p.peek() != c {
		return false
	}
	p.at++
	return true
}

func (p *parser) failAt(message string) {
	before := p.src[:p.at]
	line, start := 1+bytes.Count(before, []byte("\n")), bytes.LastIndexByte(before, '\n')+1
	column := length16(string(before[start:])) + 1
	panic(syntaxError(fmt.Sprintf("%s at position %d (line %d column %d)", message, length16(string(before)), line, column)))
}

func (p *parser) unexpected() {
	if p.at >= len(p.src) {
		panic(syntaxError("Unexpected end of JSON input"))
	}
	all, at := []rune(string(p.src)), len([]rune(string(p.src[:p.at])))
	from, to, before, after := 0, len(all), "", ""
	if len(all) > 20 {
		if at >= 10 {
			from, before = at-10, "..."
		}
		if at < len(all)-10 {
			to, after = at+10, "..."
		}
	}
	panic(syntaxError(fmt.Sprintf("Unexpected token '%c', %s\"%s\"%s is not valid JSON", all[at], before, string(all[from:to]), after)))
}

func (p *parser) value() any {
	switch c := p.peek(); {
	case c == '{':
		return p.object()
	case c == '[':
		return p.array()
	case c == '"':
		return p.string()
	case c == '-' || digit(c):
		return p.number()
	}
	for word, v := range map[string]any{"true": true, "false": false, "null": nil} {
		if p.char() != word[0] {
			continue
		}
		for i := range word {
			if p.char() != word[i] {
				p.unexpected()
			}
			p.at++
		}
		return v
	}
	p.unexpected()
	return nil
}

func (p *parser) object() any {
	out := &object{}
	p.at++
	if p.take('}') {
		return out
	}
	message := "Expected property name or '}' in JSON"
	for {
		if p.peek() != '"' {
			p.failAt(message)
		}
		key := p.string()
		if !p.take(':') {
			p.failAt("Expected ':' after property name in JSON")
		}
		out.set(key, p.value())
		if p.take('}') {
			return out
		}
		if !p.take(',') {
			p.failAt("Expected ',' or '}' after property value in JSON")
		}
		message = "Expected double-quoted property name in JSON"
	}
}

func (p *parser) array() any {
	out := []any{}
	p.at++
	if p.take(']') {
		return out
	}
	for {
		out = append(out, p.value())
		if p.take(']') {
			return out
		}
		if !p.take(',') {
			p.failAt("Expected ',' or ']' after array element in JSON")
		}
	}
}

func (p *parser) string() string {
	start := p.at
	for p.at++; p.char() != '"'; p.at++ {
		switch c := p.char(); {
		case p.at >= len(p.src):
			p.failAt("Unterminated string in JSON")
		case c < ' ':
			p.failAt("Bad control character in string literal in JSON")
		case c == '\\':
			p.at++
			if p.char() == 'u' {
				for range 4 {
					p.at++
					if _, err := strconv.ParseUint(string(p.char()), 16, 8); err != nil {
						p.failAt("Bad Unicode escape in JSON")
					}
				}
			} else if p.at >= len(p.src) {
				p.failAt("Unterminated string in JSON")
			} else if bytes.IndexByte([]byte(`"\/bfnrt`), p.char()) < 0 {
				p.failAt("Bad escaped character in JSON")
			}
		}
	}
	p.at++
	var s string
	_ = json.Unmarshal(p.src[start:p.at], &s)
	return s
}

func digit(c byte) bool { return '0' <= c && c <= '9' }

func (p *parser) number() any {
	start := p.at
	digits := func(message string) {
		if !digit(p.char()) {
			p.failAt(message)
		}
		for digit(p.char()) {
			p.at++
		}
	}
	if p.char() == '-' {
		p.at++
	}
	if p.char() == '0' {
		if p.at++; digit(p.char()) {
			p.failAt("Unexpected number in JSON")
		}
	} else {
		digits("No number after minus sign in JSON")
	}
	if p.char() == '.' {
		p.at++
		digits("Unterminated fractional number in JSON")
	}
	if p.char() == 'e' || p.char() == 'E' {
		if p.at++; p.char() == '+' || p.char() == '-' {
			p.at++
		}
		digits("Exponent part is missing a number in JSON")
	}
	f, _ := strconv.ParseFloat(string(p.src[start:p.at]), 64)
	return f
}
