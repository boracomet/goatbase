// Package lite is Gobibase without PostgreSQL: Auth, REST, Storage and
// Realtime on one SQLite file, for small projects.
package lite

import (
	"context"
	"os"
	"path/filepath"

	"gobibase/internal/config"
	"gobibase/internal/gateway"
	"gobibase/internal/jwt"
	litedb "gobibase/internal/lite/db"
	"gobibase/internal/realtime"
	"gobibase/internal/rest"
	"gobibase/internal/storage"
)

// Server holds the services and their database.
type Server struct {
	db   *litedb.DB
	s    gateway.Services
	stop context.CancelFunc
}

// New opens <data dir>/gobibase.db, creating it if needed. Auth reads its
// options from the GOTRUE_* environment like GoTrue, see config.ExportAuthEnv.
func New(ctx context.Context, cfg *config.Config, v *jwt.Verifier) (*Server, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	db, err := litedb.Open(ctx, filepath.Join(cfg.DataDir, "gobibase.db"))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Server{db: db, stop: cancel}
	if err := s.start(ctx, cfg, v); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Server) start(ctx context.Context, cfg *config.Config, v *jwt.Verifier) error {
	cfg.ExportAuthEnv()
	a, err := newAuth(s.db)
	if err != nil {
		return err
	}
	s.s.Auth = a
	if s.s.Rest, err = rest.NewLite(cfg, v, s.db); err != nil {
		return err
	}
	if s.s.Storage, err = storage.NewLite(ctx, cfg, v, s.db); err != nil {
		return err
	}
	s.s.Realtime = realtime.NewLite(ctx, cfg, v, s.db)
	return nil
}

// Services returns the handlers for the gateway. Studio and Meta are nil.
func (s *Server) Services() gateway.Services { return s.s }

// Close ends the realtime connections and closes the database.
func (s *Server) Close() error {
	s.stop()
	return s.db.Close()
}

// Query runs SQL as administrator and returns the rows of the last statement.
// Like Exec it understands PostgreSQL's policy, row security and grant
// statements.
func (s *Server) Query(ctx context.Context, sql string, args ...any) (columns []string, rows [][]any, err error) {
	return s.db.Query(ctx, sql, args...)
}

// Exec runs a script as administrator in one transaction.
func (s *Server) Exec(ctx context.Context, script string) error { return s.db.Exec(ctx, script) }

// Column describes a column for the dashboard.
type Column struct {
	Name       string  `json:"name"`
	Type       string  `json:"type"` // as declared
	PGType     string  `json:"pg_type"`
	Nullable   bool    `json:"nullable"`
	Default    *string `json:"default"`
	Generated  bool    `json:"generated"`
	PrimaryKey bool    `json:"primary_key"`
}

// Table describes a table or view. Tables of Auth, Storage and Realtime are
// called "auth.users" and so on.
type Table struct {
	Name        string              `json:"name"`
	View        bool                `json:"view"`
	RLS         bool                `json:"rls"`
	Columns     []Column            `json:"columns"`
	ForeignKeys []litedb.ForeignKey `json:"foreign_keys"`
	Grants      map[string][]string `json:"grants"` // explicit ones, by role
}

// Tables lists all tables but the internal ones, by name.
func (s *Server) Tables(ctx context.Context) ([]Table, error) {
	return tables(s.db.Schema()), ctx.Err()
}

// Policies lists the policies by table and name.
func (s *Server) Policies(ctx context.Context) ([]litedb.Policy, error) {
	return s.db.Schema().Policies(), ctx.Err()
}
