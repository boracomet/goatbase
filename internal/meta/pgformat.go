package meta

import (
	"regexp"
	"slices"
	"strings"
)

// Quoting as the npm package pg-format does it, which decides how names appear
// in error messages and in the generated statements.

var plainIdent = regexp.MustCompile(`^[a-z_][a-z0-9_$]*$`)

var reserved = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`
		aes128 aes256 all allowoverwrite analyse analyze and any array as asc authorization backup
		between binary blanksasnull both bytedict case cast check collate column constraint create
		credentials cross current_date current_time current_timestamp current_user current_user_id
		default deferrable deflate defrag delta delta32k desc disable distinct do else emptyasnull
		enable encode encrypt encryption end except explicit false for foreign freeze from full
		globaldict256 globaldict64k grant group gzip having identity ignore ilike in initially
		inner intersect into is isnull join leading left like limit localtime localtimestamp lun
		luns lzo lzop minus mostly13 mostly32 mostly8 natural new not notnull null nulls off
		offline offset old on only open or order outer overlaps parallel partition percent placing
		primary raw readratio recover references rejectlog resort restore right select
		session_user similar some sysdate system table tag tdes text255 text32k then to top
		trailing true truncatecolumns union unique user using verbose wallet when where with
		without`) {
		m[w] = true
	}
	return m
}()

func ident(v any) string {
	switch x := v.(type) {
	case nil, undefined:
		panic(thrown("SQL identifier cannot be null or undefined"))
	case bool:
		if x {
			return `"t"`
		}
		return `"f"`
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			if _, ok := e.([]any); ok {
				panic(thrown("Nested array to grouped list conversion is not supported for SQL identifier"))
			}
			out[i] = ident(e)
		}
		return strings.Join(out, ",")
	case *object:
		panic(thrown("SQL identifier cannot be an object"))
	}
	s := text(v)
	if plainIdent.MatchString(s) && !reserved[s] {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func literal(v any) string {
	cast := ""
	var s string
	switch x := v.(type) {
	case nil, undefined:
		return "NULL"
	case bool:
		if x {
			return "'t'"
		}
		return "'f'"
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			if inner, ok := e.([]any); ok {
				list := make([]string, len(inner))
				for j := range inner {
					list[j] = literal(inner[j])
				}
				out[i] = "(" + strings.Join(list, ", ") + ")"
				if i > 0 {
					out[i] = " " + out[i]
				}
				continue
			}
			out[i] = literal(e)
		}
		return strings.Join(out, ",")
	case *object:
		s, cast = string(stringify(x)), "::jsonb"
	default:
		s = text(v)
	}
	q := "'" + strings.ReplaceAll(s, "'", "''") + "'"
	if strings.Contains(q, `\`) {
		q = "E" + strings.ReplaceAll(q, `\`, `\\`)
	}
	return q + cast
}

// in is "IN (…)" for a list of values, empty for none.
func in(values ...any) string { return list("IN", values) }

func list(op string, values []any) string {
	if len(values) == 0 {
		return ""
	}
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = literal(v)
	}
	return op + " (" + strings.Join(out, ",") + ")"
}

var systemSchemas = []any{"information_schema", "pg_catalog", "pg_toast"}

// schemaFilter prefers the included schemas to the excluded ones.
func schemaFilter(included, excluded []any, system bool) string {
	if len(included) > 0 {
		return list("IN", included)
	}
	if !system {
		excluded = slices.Concat(systemSchemas, excluded)
	}
	return list("NOT IN", excluded)
}
