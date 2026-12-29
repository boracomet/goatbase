package rest

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

type payload struct {
	raw  []byte
	form []param // arguments of a form encoded RPC
	isUE bool
	keys []string
}

// parseBody validates a request body as far as PostgREST does and collects
// the column (or argument) names it sets.
func parseBody(body []byte, ct mediaType, act action, q *queryParams) (payload, *apiError) {
	if act == actRead || act == actDelete || act == actCallRead {
		return payload{}, nil
	}
	rpc := act == actCall
	switch {
	case ct.name == mtJSON.name:
		if q.hasColumns && act != actUpsert {
			return payload{raw: body, keys: q.columns}, nil
		}
		if len(body) == 0 && rpc {
			return payload{raw: body}, nil
		}
		return jsonPayload(body)
	case ct.name == mtCSV.name:
		return csvPayload(body)
	case ct.name == mtForm.name:
		var p payload
		m := map[string]string{}
		for _, kv := range splitQuery(string(body)) {
			p.form = append(p.form, kv.param)
			p.keys = append(p.keys, kv.name)
			m[kv.name] = kv.val
		}
		p.keys = sortedSet(p.keys)
		if p.isUE = rpc; !rpc {
			p.raw = toJSON(m)
		}
		return p, nil
	case rpc && (ct.name == "text/plain" || ct.name == "text/xml" || ct.name == mtOctet.name):
		return payload{raw: body}, nil
	}
	return payload{}, errBody("Content-Type not acceptable: " + ct.name)
}

func jsonPayload(body []byte) (payload, *apiError) {
	none := payload{raw: []byte("[]")}
	if !json.Valid(body) {
		return none, errBody("Empty or invalid json")
	}
	keysOf := func(b []byte) ([]string, bool) {
		var m map[string]json.RawMessage
		if !isObject(b) || json.Unmarshal(b, &m) != nil {
			return nil, false
		}
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		return sortedSet(out), true
	}
	if keys, ok := keysOf(body); ok {
		return payload{raw: body, keys: keys}, nil
	}
	var rows []json.RawMessage
	if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
		return none, nil // scalars count as an empty array
	}
	mismatch := errBody("All object keys must match")
	first, ok := keysOf(rows[0])
	if !ok {
		return none, mismatch
	}
	want := strings.Join(first, "\x00")
	for _, r := range rows[1:] {
		if k, ok := keysOf(r); !ok || strings.Join(k, "\x00") != want {
			return none, mismatch
		}
	}
	return payload{raw: body, keys: first}, nil
}

func isObject(b []byte) bool {
	b = bytes.TrimLeft(b, " \t\r\n")
	return len(b) > 0 && b[0] == '{'
}

// csvPayload turns CSV with a header into a JSON array; NULL is null. It
// accepts what the Haskell library of PostgREST accepts, which is more than
// encoding/csv does: rows may be shorter or longer than the header.
func csvPayload(body []byte) (payload, *apiError) {
	p := csvParser{in: body}
	head, err := p.record()
	if err == nil && !p.eol() {
		err = p.fail()
	}
	if err != nil {
		return payload{}, err
	}
	out, keys := []map[string]*string{}, []string(nil)
	for len(p.in) > 0 {
		row, err := p.record()
		if err == nil && !p.eol() && len(p.in) > 0 {
			err = p.fail()
		}
		if err != nil {
			return payload{}, err
		}
		if len(row) == 1 && row[0] == "" {
			continue // a blank line
		}
		n := min(len(row), len(head))
		m := make(map[string]*string, n)
		for i := range n {
			if m[head[i]] = nil; row[i] != "NULL" {
				m[head[i]] = &row[i]
			}
		}
		names := sortedSet(head[:n])
		if len(out) == 0 {
			keys = names
		} else if !slices.Equal(names, keys) {
			return payload{}, errBody("All lines must have same number of fields")
		}
		out = append(out, m)
	}
	return payload{raw: toJSON(out), keys: keys}, nil
}

type csvParser struct{ in []byte }

func (p *csvParser) record() (row []string, err *apiError) {
	for {
		if len(p.in) > 0 && p.in[0] == '"' {
			// The field ends at a quote that is not doubled, or with the input.
			i, closed := 1, false
			for ; i < len(p.in) && (p.in[i] == '"' || !closed); i++ {
				closed = p.in[i] == '"' && !closed
			}
			f := p.in[1:i]
			row = append(row, strings.ReplaceAll(string(f[:max(len(f)-1, 0)]), `""`, `"`))
			p.in = p.in[i:]
		} else {
			i := bytes.IndexAny(p.in, "\",\r\n")
			if i < 0 {
				i = len(p.in)
			}
			row = append(row, string(p.in[:i]))
			p.in = p.in[i:]
		}
		if len(p.in) == 0 || p.in[0] != ',' {
			return row, nil
		}
		p.in = p.in[1:]
	}
}

func (p *csvParser) eol() bool {
	n := 0
	switch {
	case bytes.HasPrefix(p.in, []byte("\r\n")):
		n = 2
	case len(p.in) > 0 && (p.in[0] == '\n' || p.in[0] == '\r'):
		n = 1
	}
	p.in = p.in[n:]
	return n > 0
}

func (p *csvParser) fail() *apiError {
	msg, at := "Failed reading: satisfy", p.in
	if len(at) == 0 {
		msg = "not enough input"
	}
	if len(at) > 100 {
		return errBody("parse error (" + msg + ") at " + string(at[:100]) + " (truncated)")
	}
	return errBody("parse error (" + msg + ") at " + showString(latin1(string(at))))
}
