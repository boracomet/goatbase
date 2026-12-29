// Package studio renders the dashboard with Go templates.
package studio

import (
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"gobibase/internal/config"
)

// Services are called in-process, with the service key.
type Services struct{ Auth, Storage, Rest http.Handler }

type Studio struct {
	cfg *config.Config
	db  *pgxpool.Pool
	svc Services
	h   http.Handler
}

func New(cfg *config.Config, db *pgxpool.Pool, svc Services) *Studio {
	return &Studio{cfg: cfg, db: db, svc: svc, h: http.NotFoundHandler()}
}

func (s *Studio) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.h.ServeHTTP(w, r) }

// Meta is the postgres-meta API behind /pg/.
func (s *Studio) Meta() http.Handler { return http.NotFoundHandler() }
