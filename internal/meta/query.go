package meta

import (
	"strconv"
	"strings"
	"time"
)

func (q *request) queryText() string {
	var v any = undefined{}
	switch b := q.body.(type) {
	case undefined:
		panic(thrown("Cannot read properties of undefined (reading 'query')"))
	case nil:
		panic(thrown("Cannot read properties of null (reading 'query')"))
	case *object:
		v = b.get("query")
	}
	if !truthy(v) {
		panic(thrown("query not found"))
	}
	return text(v)
}

// runQuery executes any SQL with the rights of the pool's role.
func runQuery(q *request) (any, error) {
	sql := q.queryText()
	params := q.body.(*object).get("parameters")
	list, isList := params.([]any)
	if truthy(params) && !isList {
		q.status = 400
		return describe(failure("Query values must be an array"), sql, 0), nil
	}
	prefix := ""
	if v, ok := q.params.get("statementTimeoutSecs").(string); ok {
		prefix = "SET statement_timeout='" + v + "s'; SET idle_session_timeout='" + v + "s';"
	}
	s, err := q.begin()
	if err == nil {
		s.dirty = true
		if v, ok := q.params.get("queryTimeoutSecs").(string); ok {
			secs, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
			s.timeout = time.Duration(secs * float64(time.Second))
		}
		var rows []*object
		if len(list) > 0 {
			rows, err = s.execParams(q.Context(), prefix+sql, list)
		} else {
			rows, err = s.exec(q.Context(), prefix+sql)
		}
		if err == nil {
			return rows, nil
		}
	}
	body := describe(err, sql, len(prefix))
	if _, ok := q.body.(*object).get("query").(string); !ok && body.get("position") != nil && !isUndefined(body.get("position")) {
		panic(thrown("sql.split is not a function"))
	}
	q.status = errorCode(body.str("message"), 400)
	return body, nil
}

func formatQuery(q *request) (any, error) {
	if q.body.(*object).str("query") == "" {
		return plain(""), nil
	}
	return needsParser(q)
}

func parseQueryText(q *request) (any, error) {
	q.queryText()
	return needsParser(q)
}

// needsParser answers for the routes upstream serves with PostgreSQL's own
// parser and Prettier, neither of which exists in pure Go.
func needsParser(q *request) (any, error) {
	q.status = 501
	return nil, failure("Not implemented: this server has no SQL parser")
}
