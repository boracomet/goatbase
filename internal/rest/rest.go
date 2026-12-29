// Package rest is a PostgREST v14 compatible REST API. Much of its logic and
// its catalog queries follow PostgREST (MIT, see sql/LICENSE).
package rest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"goatbase/internal/config"
	"goatbase/internal/db"
	"goatbase/internal/jwt"
)

// state is replaced as a whole on every reload.
type state struct {
	o *options
	c *schemaCache
}

type server struct {
	cfg      *config.Config
	verifier *jwt.Verifier
	pool     *pgxpool.Pool
	state    atomic.Pointer[state]
	reload   chan struct{}
}

// New starts the service. The handler sees paths without the public prefix.
// Until the schema cache is loaded it answers 503.
func New(ctx context.Context, cfg *config.Config, v *jwt.Verifier) (http.Handler, error) {
	pool, err := db.Open(ctx, cfg.DSN("authenticator", "goatbase_rest"), 10)
	if err != nil {
		return nil, err
	}
	s := &server{cfg: cfg, verifier: v, pool: pool, reload: make(chan struct{}, 1)}
	ready := make(chan struct{})
	go s.loader(ctx, ready)
	go s.listen(ctx)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		slog.Warn("rest: the schema cache is not loaded yet, retrying in the background")
	case <-ctx.Done():
	}
	return s, nil
}

func (s *server) loader(ctx context.Context, ready chan struct{}) {
	defer s.pool.Close()
	for first := true; ; {
		for wait := time.Second; ; wait = min(2*wait, 32*time.Second) {
			err := s.load(ctx)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return
			}
			slog.Error("rest: loading the schema cache", "error", err)
			sleep(ctx, wait)
		}
		if first {
			first = false
			close(ready)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.reload:
		}
	}
}

func (s *server) load(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// The authenticator's statement_timeout is meant for requests.
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
			return err
		}
		o, err := loadOptions(ctx, tx, s.cfg)
		if err != nil {
			return err
		}
		c, err := loadCache(ctx, tx, o)
		if err == nil {
			s.state.Store(&state{o, c})
		}
		return err
	})
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// listen reloads on NOTIFY pgrst and after every reconnect, because
// notifications sent in between are lost.
func (s *server) listen(ctx context.Context) {
	wait := time.Second
	for ctx.Err() == nil {
		err := s.listenOnce(ctx, func() { wait = time.Second })
		if ctx.Err() != nil {
			return
		}
		slog.Warn("rest: listening for schema changes, reconnecting", "error", err)
		sleep(ctx, wait)
		wait = min(2*wait, 32*time.Second)
	}
}

func (s *server) listenOnce(ctx context.Context, connected func()) error {
	c, err := pgx.Connect(ctx, s.cfg.DSN("authenticator", "goatbase_rest_listener"))
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	if _, err = c.Exec(ctx, "LISTEN pgrst"); err != nil {
		return err
	}
	connected()
	for {
		if s.state.Load() != nil {
			s.requestReload()
		}
		for {
			n, err := c.WaitForNotification(ctx)
			if err != nil {
				return err
			}
			if n.Payload == "" || n.Payload == "reload schema" || n.Payload == "reload config" {
				break
			}
		}
	}
}

func (s *server) requestReload() {
	select {
	case s.reload <- struct{}{}:
	default:
	}
}

// request is a parsed HTTP request.
type request struct {
	*http.Request
	path       string
	act        action
	head       bool
	schema     string
	negotiated bool
	target     string // table or function
	rpc, root  bool
	q          queryParams
	pref       preferences
	top        rng
	accept     []mediaType
	content    mediaType
	body       payload
	id         identity
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	head := r.Method == http.MethodHead
	st := s.state.Load()
	if st == nil {
		errNoCache.write(w, head)
		return
	}
	id, e := authenticate(st.o, s.verifier, r.Header.Get("Authorization"))
	if e != nil {
		e.write(w, head)
		return
	}
	resp, err := s.serve(st, r, id)
	if err != nil {
		if r.Context().Err() != nil && errors.Is(err, context.Canceled) {
			return
		}
		dbError(err, id.authed).write(w, head)
		return
	}
	resp.write(w, head)
}

func (s *server) serve(st *state, hr *http.Request, id identity) (*response, error) {
	body, err := io.ReadAll(hr.Body)
	if err != nil {
		return nil, errBody("Could not read the request body")
	}
	r, e := parseRequest(st, hr, body)
	if e != nil {
		return nil, e
	}
	r.id = id
	t := qi{r.schema, r.target}
	switch {
	case r.Method == http.MethodOptions:
		return st.info(r, t)
	case r.root:
		return s.openAPI(st, r)
	case r.rpc:
		return s.call(st, r, t)
	}
	tb := st.c.tables[t]
	if tb == nil {
		return nil, st.c.errNoTable(t)
	}
	pl := &planner{c: st.c, o: st.o, act: r.act, q: &r.q, target: t}
	read, e := pl.read()
	if e != nil {
		return nil, e
	}
	var m *mutation
	if r.act.mutation() {
		if m, e = pl.mutate(r.pref, r.body.keys, read); e != nil {
			return nil, e
		}
	}
	h, e := st.c.negotiate(st.o, r.act, r.head, r.pref, t, r.accept, read.defaultSelect())
	if e != nil {
		return nil, e
	}
	if m != nil {
		return s.runMutation(st, r, tb, read, m, h)
	}
	return s.runRead(st, r, t, read, h)
}

func parseRequest(st *state, hr *http.Request, body []byte) (*request, *apiError) {
	r := &request{Request: hr, path: hr.URL.EscapedPath(), head: hr.Method == http.MethodHead}
	if e := r.resource(st.o); e != nil {
		return nil, e
	}
	if e := r.profile(st.o.schemas); e != nil {
		return nil, e
	}
	if e := r.action(); e != nil {
		return nil, e
	}
	var e *apiError
	if r.q, e = parseQuery(hr.URL.RawQuery, r.act == actCallRead && hr.Method != http.MethodOptions); e != nil {
		return nil, e
	}
	if r.top, e = requestRanges(hr.Method, r.q.ranges, hr.Header); e != nil {
		return nil, e
	}
	r.content = mtJSON
	if ct := hr.Header.Get("Content-Type"); ct != "" {
		r.content = parseMedia(ct)
	}
	if hr.Method != http.MethodOptions {
		if r.body, e = parseBody(body, r.content, r.act, &r.q); e != nil {
			return nil, e
		}
	}
	r.pref = parsePrefer(hr.Header, st.o.txOverride, func(z string) bool { _, ok := st.c.zones[z]; return ok })
	if hr.Method != http.MethodOptions && !r.root && r.pref.strict() && len(r.pref.invalid) > 0 {
		return nil, &apiError{status: 400, Code: "PGRST122", Message: "Invalid preferences given with handling=strict",
			Details: "Invalid preferences: " + strings.Join(r.pref.invalid, ", ")}
	}
	r.accept = acceptedMedia(strings.Join(hr.Header.Values("Accept"), ","))
	return r, nil
}

func (r *request) resource(o *options) *apiError {
	segs := strings.Split(strings.TrimPrefix(r.path, "/"), "/")
	for i, p := range segs {
		if u, err := url.PathUnescape(p); err == nil {
			segs[i] = u
		}
	}
	switch {
	case len(segs) == 1 && segs[0] == "":
		if o.openAPIMode == "disabled" {
			return &apiError{status: 404, Code: "PGRST126", Message: "Root endpoint metadata is disabled"}
		}
		if r.root = o.rootSpec == nil; !r.root {
			r.rpc, r.target = true, o.rootSpec.name
		}
	case len(segs) == 1:
		r.target = segs[0]
	case len(segs) == 2 && segs[0] == "rpc":
		r.rpc, r.target = true, segs[1]
	default:
		return &apiError{status: 404, Code: "PGRST125", Message: "Invalid path specified in request URL"}
	}
	return nil
}

func (r *request) profile(schemas []string) *apiError {
	h := "Accept-Profile"
	switch r.Method {
	case "POST", "PATCH", "PUT", "DELETE":
		h = "Content-Profile"
	}
	p := r.Header.Values(h)
	if len(p) == 0 {
		r.schema, r.negotiated = schemas[0], len(schemas) != 1
		return nil
	}
	if r.schema, r.negotiated = p[0], true; !slices.Contains(schemas, p[0]) {
		return &apiError{status: 406, Code: "PGRST106", Message: "Invalid schema: " + p[0],
			Hint: "Only the following schemas are exposed: " + strings.Join(schemas, ", ")}
	}
	return nil
}

func (r *request) action() *apiError {
	switch m := r.Method; {
	case r.rpc && (m == "GET" || m == "HEAD" || m == "OPTIONS"):
		r.act = actCallRead
	case r.rpc && m == "POST":
		r.act = actCall
	case r.rpc:
		return &apiError{status: 405, Code: "PGRST101", Message: "Cannot use the " + m + " method on RPC"}
	case m == "GET" || m == "HEAD" || m == "OPTIONS":
		r.act = actRead
	case r.root:
		return errMethod(m)
	case m == "POST":
		r.act = actInsert
	case m == "PATCH":
		r.act = actUpdate
	case m == "PUT":
		r.act = actUpsert
	case m == "DELETE":
		r.act = actDelete
	default:
		return errMethod(m)
	}
	return nil
}
