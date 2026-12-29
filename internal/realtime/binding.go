package realtime

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// binding is one entry of postgres_changes.
type binding struct {
	c      *channel
	hash   uint32    // the id the client knows it by
	id     uuid.UUID // subscription_id of its rows in realtime.subscription
	legacy bool
	claims string

	action, schema, table string
	filters               []filter
	columns               []string // nil for all
	err                   *subscribeError
}

type filter struct {
	column, op, value string
	negate            bool
}

// subscribeError is a problem with the request itself: a retry cannot help.
type subscribeError struct{ msg string }

func (e *subscribeError) Error() string { return e.msg }

func newBinding(s *server, c *channel, params map[string]any, legacy bool) *binding {
	h := fnv.New32a()
	h.Write(encode(params))
	b := &binding{c: c, hash: h.Sum32() & 0x7ffffff, legacy: legacy, id: uuid.Must(uuid.NewUUID())}
	// The end of the id tells which server the row belongs to.
	copy(b.id[10:12], "gb")
	binary.BigEndian.PutUint32(b.id[12:], s.instance)
	b.parse(params)
	return b
}

// legacyChange reads the topic of the old API: schema:table:filter.
func legacyChange(topic string) map[string]any {
	parts := strings.SplitN(topic, ":", 3)
	if parts[0] == "" {
		return nil
	}
	p := map[string]any{}
	for i, name := range []string{"schema", "table", "filter"} {
		if i < len(parts) {
			p[name] = parts[i]
		}
	}
	return p
}

func (b *binding) parse(p map[string]any) {
	b.action = "*"
	if e, _ := p["event"].(string); e != "" {
		switch e = strings.ToUpper(e); e {
		case "INSERT", "UPDATE", "DELETE":
			b.action = e
		}
	}
	fail := func(msg string) { b.err = &subscribeError{msg} }
	switch sel := p["select"].(type) {
	case []any:
		b.columns = []string{}
		for _, v := range sel {
			if s, ok := v.(string); ok {
				b.columns = append(b.columns, s)
			}
		}
	case string:
		fail("Error parsing `select` params: expected a list of column name strings, e.g. select: [\"col1\", \"col2\"]")
		return
	}
	schema, isSchema := p["schema"].(string)
	table, isTable := p["table"].(string)
	text, isFilter := p["filter"].(string)
	_, hasSchema := p["schema"]
	_, hasTable := p["table"]
	_, hasFilter := p["filter"]
	switch {
	case isSchema && isTable && isFilter:
		filters, err := parseFilters(text)
		if err != "" {
			fail("Error parsing `filter` params: " + err)
			return
		}
		b.schema, b.table, b.filters = schema, table, filters
	case isSchema && isTable && !hasFilter:
		b.schema, b.table = schema, table
	case isSchema && !hasTable && !hasFilter:
		b.schema, b.table = schema, "*"
	case isTable && !hasSchema && !hasFilter:
		b.schema, b.table = "public", table
	default:
		shown := inspect(p)
		if p["user_token"] != nil || p["auth_token"] != nil {
			shown = "<redacted>"
		}
		fail("No subscription params provided. Please provide at least a `schema` or `table` to subscribe to: " + shown)
		return
	}
	if b.columns != nil && (b.schema == "*" || b.table == "*") {
		fail("Column selection is not supported for wildcard subscriptions. Provide an explicit schema and table name.")
	}
}

var filterOps = []string{"eq", "neq", "lt", "lte", "gt", "gte", "in", "like", "ilike", "is", "match", "imatch", "isdistinct"}

func parseFilters(text string) ([]filter, string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, ""
	}
	var out []filter
	for _, seg := range splitFilters(text) {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			return nil, "filter must not contain empty segments (check for extra commas)"
		}
		column, rest, ok := strings.Cut(seg, "=")
		if !ok {
			return nil, inspect([]any{seg})
		}
		f := filter{column: column}
		if after, not := strings.CutPrefix(rest, "not."); not {
			f.negate, rest = true, after
		}
		if f.op, f.value, ok = strings.Cut(rest, "."); !ok {
			return nil, inspect([]any{rest})
		}
		if !slices.Contains(filterOps, f.op) {
			return nil, inspect([]any{f.op, f.value})
		}
		if f.op == "in" {
			if len(f.value) < 2 || f.value[0] != '(' || f.value[len(f.value)-1] != ')' {
				return nil, "`in` filter value must be wrapped by parentheses"
			}
			f.value = "{" + f.value[1:len(f.value)-1] + "}"
		} else {
			f.value = unquote(f.value)
		}
		out = append(out, f)
	}
	return out, ""
}

// splitFilters splits at the commas that are not inside quotes or parentheses.
func splitFilters(text string) []string {
	var out []string
	depth, quoted, start := 0, false, 0
	var prev byte
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case quoted && c == '\\' && i+1 < len(text):
			i++
			c = text[i]
		case quoted:
			quoted = c != '"'
		case c == '"' && (prev == '.' || prev == '(' || prev == ','):
			quoted = true
		case c == '(':
			depth++
		case c == ')':
			depth = max(0, depth-1)
		case c == ',' && depth == 0:
			out = append(out, text[start:i])
			start, prev = i+1, 0
			continue
		}
		prev = c
	}
	return append(out, text[start:])
}

func unquote(v string) string {
	if len(v) == 0 || v[0] != '"' {
		return v
	}
	var out []byte
	for i := 1; i < len(v); i++ {
		switch {
		case v[i] == '"':
			if i == len(v)-1 {
				return string(out)
			}
			return v
		case v[i] == '\\' && i+1 < len(v):
			i++
		}
		out = append(out, v[i])
	}
	return v
}

// describe lists the parameters in the words of the original's messages.
func (b *binding) describe() string {
	filters := make([]string, len(b.filters))
	for i, f := range b.filters {
		filters[i] = fmt.Sprintf("{%s, %s, %s, %t}", inspect(f.column), inspect(f.op), inspect(f.value), f.negate)
	}
	columns := "nil"
	if b.columns != nil {
		list := make([]any, len(b.columns))
		for i, c := range b.columns {
			list[i] = c
		}
		columns = inspect(list)
	}
	return fmt.Sprintf("event: %s, schema: %s, table: %s, filters: [%s], select: %s", b.action, b.schema, b.table, strings.Join(filters, ", "), columns)
}

// inspect prints a JSON value like Elixir does.
func inspect(v any) string {
	switch v := v.(type) {
	case nil:
		return "nil"
	case string:
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\r", `\r`, "#{", `\#{`).Replace(v) + `"`
	case bool:
		return strconv.FormatBool(v)
	case json.Number:
		return v.String()
	case []any:
		s := make([]string, len(v))
		for i, e := range v {
			s[i] = inspect(e)
		}
		return "[" + strings.Join(s, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for i, k := range keys {
			keys[i] = inspect(k) + " => " + inspect(v[k])
		}
		return "%{" + strings.Join(keys, ", ") + "}"
	}
	return fmt.Sprint(v)
}

var conditionNames = map[string]string{
	"P0001": "raise_exception", "22P02": "invalid_text_representation", "42704": "undefined_object",
	"42501": "insufficient_privilege", "42703": "undefined_column", "42883": "undefined_function",
	"42P01": "undefined_table", "22003": "numeric_value_out_of_range", "22007": "invalid_datetime_format",
	"22008": "datetime_field_overflow", "2201B": "invalid_regular_expression", "42601": "syntax_error",
	"42804": "datatype_mismatch", "23502": "not_null_violation", "23514": "check_violation",
	"22023": "invalid_parameter_value", "54000": "program_limit_exceeded", "22021": "character_not_in_repertoire",
}

// describePgError formats a database error like Postgrex.
func describePgError(e *pgconn.PgError) string {
	name := conditionNames[e.Code]
	if name == "" {
		name = "unknown"
	}
	return fmt.Sprintf("%s %s (%s) %s", e.Severity, e.Code, name, e.Message)
}
