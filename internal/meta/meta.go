// Package meta is the HTTP API Studio manages a database with, a port of
// supabase/postgres-meta. The SQL in sql/ is upstream's (Apache-2.0, see
// third_party/licenses/postgres-meta.txt).
package meta

import (
	"embed"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gobibase/internal/config"
)

const maxBody = 3 << 20

type server struct{ pool *pgxpool.Pool }

// New serves the API with the rights of the pool's role. The gateway is
// expected to have checked the service key.
func New(pool *pgxpool.Pool, _ *config.Config) http.Handler {
	s := &server{pool}
	mux := http.NewServeMux()
	for _, rt := range routes {
		h := s.handle(rt)
		mux.HandleFunc(rt.method+" "+rt.path, h)
		if strings.Count(rt.path, "/") == 1 || strings.HasPrefix(rt.path, "/generators/") {
			mux.HandleFunc(rt.method+" "+rt.path+"/{$}", h)
		}
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		o := &object{}
		o.set("status", 200)
		o.set("name", "@supabase/postgres-meta")
		o.set("version", "0.0.0-automated")
		o.set("documentation", "https://github.com/supabase/postgres-meta")
		send(w, 200, o)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		o := &object{}
		o.set("date", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		send(w, 200, o)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fail(w, 404, "Not found") })
	return mux
}

// route answers with the value run returns. Its errors get the status fail,
// or 404 for a missing object when missing is set.
type route struct {
	method, path string
	query, body  *schema
	fail         int
	missing      bool
	run          func(*request) (any, error)
}

type request struct {
	*http.Request
	server  *server
	session *session
	params  *object // of the query string
	body    any
	status  int // when it is not 200
}

type plain string

var digits = regexp.MustCompile(`^\d+$`)

func (s *server) handle(rt route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id := r.PathValue("id"); strings.Contains(rt.path, "{id}") && !digits.MatchString(id) {
			fail(w, 404, "Not found")
			return
		}
		q := &request{Request: r, server: s, params: parseQuery(r.URL.RawQuery), status: 200}
		defer func() {
			if q.session != nil {
				q.session.close()
			}
			if e := recover(); e != nil {
				msg, ok := e.(thrown)
				if !ok {
					panic(e)
				}
				fail(w, 500, string(msg))
			}
		}()
		if err := q.readBody(w); err != nil {
			fail(w, 500, err.Error())
			return
		}
		msg := ""
		if rt.body != nil {
			q.body, msg = rt.body.check("body", q.body)
		}
		if msg == "" && rt.query != nil {
			_, msg = rt.query.check("querystring", q.params)
		}
		if msg != "" {
			fail(w, 400, msg)
			return
		}
		v, err := rt.run(q)
		if err != nil {
			var pe *pgconn.PgError
			text := err.Error()
			if errors.As(err, &pe) {
				text = pe.Message
			}
			fail(w, rt.status(q, text), text)
			return
		}
		send(w, q.status, v)
	}
}

func (rt route) status(q *request, msg string) int {
	switch {
	case q.status != 200:
		return q.status
	case rt.missing && strings.HasPrefix(msg, "Cannot find"):
		return 404
	case rt.method == "GET" && (rt.path == "/tables" || strings.HasSuffix(rt.path, "-privileges")):
		return errorCode(msg, rt.fail)
	}
	return rt.fail
}

func errorCode(msg string, def int) int {
	switch msg {
	case string(errConnect):
		return 504
	case "sorry, too many clients already":
		return 503
	case string(errTimeout):
		return 408
	}
	return def
}

func fail(w http.ResponseWriter, status int, msg string) {
	o := &object{}
	o.set("error", msg)
	send(w, status, o)
}

func send(w http.ResponseWriter, status int, v any) {
	var b []byte
	switch x := v.(type) {
	case undefined:
	case plain:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		b = []byte(x)
	default:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		b = stringify(v)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// parseQuery gives a string for each parameter, or a list when it repeats.
func parseQuery(s string) *object {
	unescape := func(s string) string {
		if u, err := url.QueryUnescape(s); err == nil {
			return u
		}
		return s
	}
	out := &object{}
	for _, p := range strings.Split(s, "&") {
		if p == "" {
			continue
		}
		k, v, _ := strings.Cut(p, "=")
		k, v = unescape(k), unescape(v)
		switch old := out.get(k).(type) {
		case string:
			out.set(k, []any{old, v})
		case []any:
			out.set(k, append(old, v))
		default:
			out.set(k, v)
		}
	}
	return out
}

func (q *request) readBody(w http.ResponseWriter) error {
	q.body = undefined{}
	if q.Method == "GET" || q.Method == "HEAD" {
		return nil
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, q.Body, maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return errors.New("Request body is too large")
		}
		return err
	}
	ct := q.Header.Get("Content-Type")
	kind := strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
	switch {
	case ct == "" && len(data) == 0:
	case kind == "application/json":
		if len(data) == 0 {
			if q.Method == "DELETE" && q.ContentLength == 0 {
				return nil
			}
			return errors.New("Body cannot be empty when content-type is set to 'application/json'")
		}
		q.body, err = parse(data)
		return err
	case kind == "text/plain":
		q.body = string(data)
	default:
		return errors.New("Unsupported Media Type: " + ct)
	}
	return nil
}

// args reads the properties of the body like upstream's destructuring
// parameters; first is the name JavaScript complains about.
func (q *request) args(first string) *object {
	switch b := q.body.(type) {
	case undefined:
		panic(thrown("Cannot destructure property '" + first + "' of 'undefined' as it is undefined."))
	case nil:
		panic(thrown("Cannot destructure property '" + first + "' of 'object null' as it is null."))
	case *object:
		return b
	}
	return &object{}
}

func (q *request) id() float64 {
	f, _ := strconv.ParseFloat(q.PathValue("id"), 64)
	return f
}

func (q *request) cascade() bool {
	v := q.params.get("cascade")
	return v == true || v == "true"
}

// split reads a comma separated list; nil when it is absent.
func (q *request) split(name string) []any {
	switch v := q.params.get(name).(type) {
	case string:
		out := []any{}
		for _, s := range strings.Split(v, ",") {
			out = append(out, s)
		}
		return out
	case undefined:
		return nil
	}
	panic(thrown("request.query." + name + "?.split is not a function"))
}

func (q *request) begin() (*session, error) {
	if q.session == nil {
		s, err := open(q.Context(), q.server.pool, q.Header.Get("X-Pg-Application-Name"))
		if err != nil {
			return nil, err
		}
		q.session = s
	}
	return q.session, nil
}

func (q *request) exec(sql string) ([]*object, error) {
	s, err := q.begin()
	if err != nil {
		return nil, err
	}
	return s.exec(q.Context(), sql)
}

//go:embed sql/*.sql
var sqlFiles embed.FS

var sqls = template.Must(template.ParseFS(sqlFiles, "sql/*.sql"))

// args are the filters of the queries in sql/. Those that are strings hold a
// condition such as "IN ('a')", Limit and Offset a literal.
type args struct {
	Schema, IDs, Ident, Column, Table, Name, TableName string
	Args                                               string // argument types of a function
	Limit, Offset                                      string
	DefaultRoles, SystemSchemas, ArrayTypes, AllTypes  bool
}

func render(name string, a args) string {
	var b strings.Builder
	if err := sqls.ExecuteTemplate(&b, name+".sql", a); err != nil {
		panic(err)
	}
	return b.String()
}

// page reads limit and offset. Routes whose schema makes them integers ignore
// zero, the others pass any text on.
func (q *request) page(a args) args {
	read := func(name string) string {
		if v := q.params.get(name); truthy(v) {
			return literal(v)
		}
		return ""
	}
	a.Limit, a.Offset = read("limit"), read("offset")
	return a
}

// schemas reads the parameters that select schemas.
func (q *request) schemas() string {
	v := q.params.get("include_system_schemas")
	return schemaFilter(q.split("included_schemas"), q.split("excluded_schemas"), v == true || v == "true")
}

// resource is a kind of object that can be looked up.
type resource struct {
	noun string
	load func(*request, args) ([]*object, error)
}

func (q *request) byID(res resource, id float64) (*object, error) {
	if id == 0 {
		noun := res.noun
		if noun == "index" {
			noun = "function"
		}
		return nil, failure("Invalid parameters on " + noun + " retrieve")
	}
	return q.one(res, args{IDs: in(id)}, "Cannot find a "+res.noun+" with ID "+number(id))
}

func (q *request) one(res resource, a args, missing string) (*object, error) {
	rows, err := res.load(q, a)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, failure(missing)
	}
	return rows[0], nil
}

func retrieve(res resource) func(*request) (any, error) {
	return func(q *request) (any, error) { return result(q.byID(res, q.id())) }
}

// result keeps a nil row out of the interface.
func result(o *object, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return o, nil
}

// from loads the rows of one query.
func from(name string) func(*request, args) ([]*object, error) {
	return func(q *request, a args) ([]*object, error) { return q.exec(render(name, a)) }
}

// change runs a statement and returns the object as it is afterwards.
func (q *request) change(sql string, res resource, id float64) (any, error) {
	if _, err := q.exec(sql); err != nil {
		return nil, err
	}
	return result(q.byID(res, id))
}

// remove looks the object up, drops it and returns what it was.
func remove(res resource, sql func(q *request, old *object) string) func(*request) (any, error) {
	return func(q *request) (any, error) {
		old, err := q.byID(res, q.id())
		if err != nil {
			return nil, err
		}
		if _, err := q.exec(sql(q, old)); err != nil {
			return nil, err
		}
		return old, nil
	}
}

func dropMode(cascade bool) string {
	if cascade {
		return "CASCADE"
	}
	return "RESTRICT"
}

// clause is the text for a property that is present.
func clause(v any, sql func() string) string {
	if isUndefined(v) {
		return ""
	}
	return sql()
}

// flag is one of two texts for a boolean, or nothing when it is absent.
func flag(v any, yes, no string) string {
	switch {
	case isUndefined(v):
		return ""
	case truthy(v):
		return yes
	}
	return no
}
