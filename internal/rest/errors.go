package rest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// apiError is PostgREST's error object; the field order is that of its JSON.
type apiError struct {
	status  int
	headers [][2]string
	Code    string `json:"code"`
	Details any    `json:"details"`
	Hint    any    `json:"hint"`
	Message string `json:"message"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func toJSON(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func (e *apiError) write(w http.ResponseWriter, head bool) {
	body := toJSON(e)
	h := w.Header()
	h.Set("Content-Type", mtJSON.contentType())
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Proxy-Status", "PostgREST; error="+headerSafe(e.Code))
	for _, kv := range e.headers {
		h.Set(kv[0], kv[1])
	}
	w.WriteHeader(e.status)
	if !head {
		w.Write(body)
	}
}

func headerSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 127 {
			return ' '
		}
		return r
	}, s)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func errQueryParam(msg, details string) *apiError {
	return &apiError{status: 400, Code: "PGRST100", Message: msg, Details: details}
}

func errBody(msg string) *apiError { return &apiError{status: 400, Code: "PGRST102", Message: msg} }

func errRange(details string) *apiError {
	return &apiError{status: 416, Code: "PGRST103", Message: "Requested range not satisfiable", Details: details}
}

func errMedia(accept []mediaType) *apiError {
	names := make([]string, len(accept))
	for i, m := range accept {
		names[i] = m.name
	}
	return &apiError{status: 406, Code: "PGRST107", Message: "None of these media types are available: " + strings.Join(names, ", ")}
}

func errNotEmbedded(name string) *apiError {
	return &apiError{status: 400, Code: "PGRST108", Message: "'" + name + "' is not an embedded resource in this request",
		Hint: "Verify that '" + name + "' is included in the 'select' query parameter."}
}

func errMethod(m string) *apiError {
	return &apiError{status: 405, Code: "PGRST117", Message: "Unsupported HTTP method: " + m}
}

func errSingular(n int64) *apiError {
	return &apiError{status: 406, Code: "PGRST116", Message: "Cannot coerce the result to a single JSON object",
		Details: fmt.Sprintf("The result contains %d rows", n)}
}

func errJWT(status int, code, msg string) *apiError {
	return &apiError{status: status, Code: code, Message: msg,
		headers: [][2]string{{"WWW-Authenticate", "Bearer error=\"invalid_token\", error_description=" + showString(msg)}}}
}

var errNoCache = &apiError{status: 503, Code: "PGRST002", Message: "Could not query the database for the schema cache. Retrying.",
	headers: [][2]string{{"Retry-After", "1"}}}

// dbError maps a database error. authed is false for the anonymous role.
func dbError(err error, authed bool) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		slog.Error("rest: database client", "error", err)
		return &apiError{status: 503, Code: "PGRST001", Message: "Database client error. Retrying the connection.",
			headers: [][2]string{{"Retry-After", "1"}}}
	}
	if pg.Code == "PGRST" {
		return raisedError(pg)
	}
	e := &apiError{status: pgStatus(pg, authed), Code: pg.Code, Message: pg.Message, Details: nullable(pg.Detail), Hint: nullable(pg.Hint)}
	switch e.status {
	case 401:
		e.headers = [][2]string{{"WWW-Authenticate", "Bearer"}}
	case 503:
		e.headers = [][2]string{{"Retry-After", "1"}}
	}
	return e
}

func pgStatus(e *pgconn.PgError, authed bool) int {
	c := e.Code
	switch c {
	case "23503", "23505":
		return 409
	case "25006":
		return 405
	case "21000":
		if strings.HasSuffix(e.Message, "requires a WHERE clause") {
			return 400
		}
		return 500
	case "22023":
		if strings.HasPrefix(e.Message, "role") && strings.HasSuffix(e.Message, "does not exist") {
			return 401
		}
		return 400
	case "53400":
		return 500
	case "57P01":
		return 503
	case "P0001":
		return 400
	case "42883":
		if strings.HasPrefix(e.Message, "function xmlagg(") {
			return 406
		}
		return 404
	case "42P01":
		return 404
	case "42P17":
		return 500
	case "42501":
		if authed {
			return 403
		}
		return 401
	}
	if len(c) != 5 {
		return 400
	}
	switch c[:2] {
	case "08", "53":
		return 503
	case "0L", "0P", "28":
		return 403
	case "09", "25", "2D", "38", "39", "3B", "40", "54", "55", "57", "58", "F0", "HV", "P0", "XX":
		return 500
	case "PT":
		if n, err := strconv.Atoi(c[2:]); err == nil {
			return validStatus(n)
		}
		return 500
	}
	return 400
}

// validStatus guards against codes that net/http refuses to send.
func validStatus(n int) int {
	if n < 200 || n > 999 {
		return 500
	}
	return n
}

// raisedError handles RAISE SQLSTATE 'PGRST', which controls the response.
func raisedError(pg *pgconn.PgError) *apiError {
	bad := func(details, hint string) *apiError {
		return &apiError{status: 500, Code: "PGRST121", Message: `Could not parse JSON in the "RAISE SQLSTATE 'PGRST'" error`, Details: details, Hint: hint}
	}
	const detHint = "DETAIL must be a JSON object with obligatory keys: 'status', 'headers' and optional key: 'status_text'."
	var m struct {
		Code, Message *string
		Details, Hint *string
	}
	if json.Unmarshal([]byte(pg.Message), &m) != nil || m.Code == nil || m.Message == nil {
		return bad("Invalid JSON value for MESSAGE: '"+pg.Message+"'",
			"MESSAGE must be a JSON object with obligatory keys: 'code', 'message' and optional keys: 'details', 'hint'.")
	}
	if pg.Detail == "" {
		return bad("DETAIL is missing in the RAISE statement", detHint)
	}
	var d struct {
		Status  *int
		Headers map[string]string
	}
	if json.Unmarshal([]byte(pg.Detail), &d) != nil || d.Status == nil || d.Headers == nil {
		return bad("Invalid JSON value for DETAIL: '"+pg.Detail+"'", detHint)
	}
	e := &apiError{status: validStatus(*d.Status), Code: *m.Code, Message: *m.Message}
	if m.Details != nil {
		e.Details = *m.Details
	}
	if m.Hint != nil {
		e.Hint = *m.Hint
	}
	for k, v := range d.Headers {
		e.headers = append(e.headers, [2]string{k, headerSafe(v)})
	}
	return e
}
