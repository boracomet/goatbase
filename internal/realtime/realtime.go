// Package realtime is a port of Supabase Realtime for one server and one
// project: broadcast, presence and postgres_changes over the Phoenix channel
// protocol, and the HTTP API for broadcasts.
package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gobibase/internal/config"
	"gobibase/internal/db"
	"gobibase/internal/jwt"
	litedb "gobibase/internal/lite/db"
)

type server struct {
	ctx      context.Context
	cfg      *config.Config
	jwt      *jwt.Verifier
	pool     *pgxpool.Pool
	lite     *litedb.DB // set instead of pool in the SQLite mode
	lim      limits
	log      *slog.Logger
	instance uint32 // tells servers on the same database apart
	hub      *hub
	cdc      *cdc
	stream   *stream
	sockets  atomic.Int32
	joins    bucket
}

// New brings the realtime schema up to date and returns the handler for
// everything below /realtime/v1. It runs until ctx ends.
func New(ctx context.Context, cfg *config.Config, v *jwt.Verifier) (http.Handler, error) {
	s := &server{ctx: ctx, cfg: cfg, jwt: v, lim: loadLimits(), log: slog.Default(), instance: rand.Uint32(), hub: newHub()}
	s.cdc, s.stream = newCDC(s), newStream(s)
	var err error
	if s.pool, err = db.Open(ctx, s.dsn("realtime_connect"), 5); err != nil {
		return nil, err
	}
	if err := db.Wait(ctx, s.pool, time.Minute); err != nil {
		return nil, err
	}
	conn, err := pgx.Connect(ctx, s.dsn("realtime_migrations"))
	if err != nil {
		return nil, err
	}
	err = migrate(ctx, conn)
	conn.Close(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.partitions(ctx); err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, deleteStaleSQL, int64(lockClass)); err != nil {
		return nil, err
	}
	go s.janitor()
	return s.routes(), nil
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /websocket", s.serveWebsocket)
	mux.HandleFunc("GET /socket/websocket", s.serveWebsocket)
	mux.HandleFunc("POST /api/broadcast", s.serveBatch)
	mux.HandleFunc("POST /api/broadcast/{topic}/events/{event}", s.serveSingle)
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"message": "Success"})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeText(w, http.StatusNotFound) })
	return mux
}

func (s *server) dsn(app string) string { return s.cfg.DSN("supabase_admin", app) }

func (s *server) slotName(base string) string { return fmt.Sprintf("%s_%08x", base, s.instance) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	b, _ := json.Marshal(v)
	w.Write(b)
}

func writeText(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write([]byte(http.StatusText(status)))
}
