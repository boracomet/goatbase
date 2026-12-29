package storage

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

type authMode int

const (
	authUser     authMode = iota // a valid token is required
	authToken                    // the same, but a missing header is a bad token
	authOptional                 // a bad or missing token means anon
	authNone                     // the handler has another proof, or none is needed
	authService                  // service_role only
)

// request carries one call through its handler.
type request struct {
	s       *Server
	w       http.ResponseWriter
	r       *http.Request
	url, op string
	id      identity
	authed  bool
	bucket  string
	key     string
	body    values
	query   values
	headers string
}

type route struct {
	method, pattern string
	op              string
	auth            authMode
	body, query     *schema
	handle          func(*request) error
}

// match binds :b to one segment and * to the rest of the raw path.
func (rt *route) match(path string) (bucketName, key string, ok bool) {
	p := rt.pattern
	for {
		pi, si := strings.IndexByte(p[1:], '/')+1, strings.IndexByte(path[min(1, len(path)):], '/')+1
		pseg, sseg := p, path
		if pi > 0 {
			pseg = p[:pi]
		}
		if si > 0 {
			sseg = path[:si]
		}
		switch pseg {
		case "/*":
			if path == "" {
				return "", "", false
			}
			return bucketName, path[1:], true
		case "/:b":
			if len(sseg) < 2 {
				return "", "", false
			}
			bucketName = sseg[1:]
		default:
			if pseg != sseg {
				return "", "", false
			}
		}
		if pi == 0 || si == 0 {
			// Both must end together, except that * may match nothing.
			return bucketName, "", pi == 0 && si == 0
		}
		p, path = p[pi:], path[si:]
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	q := &request{s: s, w: w, r: r, url: r.URL.RequestURI()}
	defer func() {
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			slog.Error("storage panic", "path", path, "panic", v)
			writeErr(w, errInternal("Internal Server Error"))
		}
	}()
	if s.lite != nil {
		if strings.HasPrefix(path, "/s3") || strings.HasPrefix(path, "/upload/resumable") {
			what := "Resumable uploads are"
			if path[1] == 's' {
				what = "The S3 protocol is"
			}
			writeErr(w, errLite(what))
			return
		}
	}
	switch {
	case path == "/s3" || strings.HasPrefix(path, "/s3/"):
		q.serveS3(strings.TrimPrefix(path, "/s3"))
		return
	case path == "/upload/resumable" || strings.HasPrefix(path, "/upload/resumable/"):
		q.serveTUS(strings.TrimPrefix(path, "/upload/resumable"))
		return
	}
	if len(path) > 1 && strings.Count(path, "/") == 2 {
		path = strings.TrimSuffix(path, "/")
	}
	rt, b, k := findRoute(r.Method, path)
	if rt == nil && r.Method == http.MethodHead {
		rt, b, k = findRoute(http.MethodGet, path)
	}
	if rt == nil {
		notFound(w, r, path)
		return
	}
	var err error
	q.bucket, _ = url.PathUnescape(b)
	q.key, _ = url.PathUnescape(k)
	q.op = rt.op
	if err = q.prepare(rt); err == nil {
		err = rt.handle(q)
	}
	if err != nil {
		if e := asError(err); e.Status >= 500 && r.Context().Err() == nil {
			slog.Error("storage", "op", q.op, "err", err)
		}
		writeErr(w, err)
	}
}

func findRoute(method, path string) (*route, string, string) {
	for i := range routes {
		if routes[i].method != method {
			continue
		}
		if b, k, ok := routes[i].match(path); ok {
			return &routes[i], b, k
		}
	}
	return nil, "", ""
}

func notFound(w http.ResponseWriter, r *http.Request, path string) {
	msg := "Route " + r.Method + ":" + r.URL.RequestURI() + " not found"
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	switch first {
	case "object", "bucket", "render", "cdn", "vector":
		b := encodeJSON(errBody{"404", "Not Found", msg, "InvalidRequest"})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(404)
		_, _ = w.Write(b)
	default:
		writeJSON(w, 404, struct {
			Message    string `json:"message"`
			Error      string `json:"error"`
			StatusCode int    `json:"statusCode"`
		}{msg, "Not Found", 404})
	}
}

const maxJSONBody = 1 << 20

// prepare validates in the order Fastify does: body, query, headers, token.
func (q *request) prepare(rt *route) error {
	if rt.body != nil {
		body, err := q.readJSON()
		if err != nil {
			return err
		}
		v, msg := rt.body.check("body", body)
		if msg != "" {
			return errValidation(msg)
		}
		q.body, _ = v.(map[string]any)
	}
	raw := map[string]any{}
	for k, v := range q.r.URL.Query() {
		if len(v) == 1 {
			raw[k] = v[0]
		} else {
			list := make([]any, len(v))
			for i := range v {
				list[i] = v[i]
			}
			raw[k] = list
		}
	}
	q.query = raw
	if rt.query != nil {
		if _, msg := rt.query.check("querystring", raw); msg != "" {
			return errValidation(msg)
		}
	}
	_, hasAuth := q.r.Header["Authorization"]
	if !hasAuth && (rt.auth == authUser || rt.auth == authService) {
		return errValidation("headers must have required property 'authorization'")
	}
	return q.login(rt.auth)
}

func (q *request) login(mode authMode) error {
	anon := identity{role: "anon", claims: `{"role":"anon"}`}
	if mode == authNone {
		q.id = q.s.super
		return nil
	}
	token := bearer(q.r)
	anon.jwt = token
	if token == "" && mode == authOptional {
		q.id = anon
		return nil
	}
	id, err := q.s.authenticate(token)
	if err != nil {
		if mode == authOptional {
			q.id = anon
			return nil
		}
		return errAccessDenied(err.Error())
	}
	q.id, q.authed = id, true
	if mode == authService && id.role != "service_role" {
		e := errAccessDenied("Access denied: Invalid role")
		e.REST = 403
		return e
	}
	return nil
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:6], "bearer") && (h[6] == ' ' || h[6] == '\t') {
		return strings.TrimLeft(h[7:], " \t")
	}
	return h
}

func fastifyErr(status int, code, msg string) *Error {
	e := newErr(status, code, "FastifyError", msg)
	e.REST = status
	return e
}

func (q *request) readJSON() (any, error) {
	b, err := io.ReadAll(io.LimitReader(q.r.Body, maxJSONBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxJSONBody {
		return nil, fastifyErr(413, "EntityTooLarge", "Request body is too large")
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(q.r.Header.Get("Content-Type"), ";")[0]))
	switch {
	case ct == "" && len(b) == 0:
		return nil, nil
	case ct == "text/plain":
		return string(b), nil
	case ct != "application/json":
		e := newErr(415, "InvalidMimeType", "invalid_mime_type", "Invalid Content-Type header")
		return nil, e
	case len(b) == 0:
		return nil, fastifyErr(400, "InvalidRequest", "Body cannot be empty when content-type is set to 'application/json'")
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	if dec.Decode(&v) != nil || dec.More() {
		return nil, fastifyErr(400, "InvalidRequest", "Body is not valid JSON but content-type is set to 'application/json'")
	}
	return v, nil
}

func (q *request) headersJSON() string {
	if q.headers == "" {
		m := make(map[string]string, len(q.r.Header)+1)
		for k, v := range q.r.Header {
			m[strings.ToLower(k)] = strings.Join(v, ", ")
		}
		m["host"] = q.r.Host
		q.headers = string(encodeJSON(m))
	}
	return q.headers
}

func (q *request) json(v any) error {
	writeJSON(q.w, 200, v)
	return nil
}

func (q *request) message(m string) error { return q.json(message{m}) }
