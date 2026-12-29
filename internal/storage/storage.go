// Package storage is a Go port of supabase/storage (storage-api, Apache-2.0):
// buckets, objects, signed URLs, TUS uploads, the S3 protocol and image
// transformations, with access decided by row level security.
package storage

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gobibase/internal/config"
	"gobibase/internal/db"
	"gobibase/internal/jwt"
	litedb "gobibase/internal/lite/db"
)

// apiVersion is the storage-api release this port was compared with.
const apiVersion = "1.112.8"

const (
	maxPool       = 10
	uploadURLLife = 7200 // seconds a signed upload URL is valid
)

// Server answers /storage/v1 with the prefix already removed.
type Server struct {
	cfg      *config.Config
	verifier *jwt.Verifier
	pool     *pgxpool.Pool
	lite     *litedb.DB // set instead of pool in the SQLite mode
	files    backend
	staging  *fileBackend // local disk, where resumable uploads grow
	super    identity
	images   chan struct{}
	ctx      context.Context
}

// New migrates the storage schema and returns the handler.
func New(ctx context.Context, cfg *config.Config, v *jwt.Verifier) (http.Handler, error) {
	dsn := cfg.DSN("supabase_storage_admin", "gobibase_storage")
	pool, err := db.Open(ctx, dsn, maxPool)
	if err != nil {
		return nil, err
	}
	if err := db.Wait(ctx, pool, time.Minute); err != nil {
		pool.Close()
		return nil, err
	}
	if err := migrate(ctx, dsn); err != nil {
		pool.Close()
		return nil, err
	}
	s := &Server{cfg: cfg, verifier: v, pool: pool, images: make(chan struct{}, 2), ctx: ctx}
	s.super = identity{role: "service_role", claims: `{"role":"service_role"}`, jwt: cfg.ServiceKey}
	if raw, _, err := tokenPayload(cfg.ServiceKey); err == nil {
		s.super.claims = string(raw)
	}
	if err := s.openFiles(); err != nil {
		pool.Close()
		return nil, err
	}
	go s.sweepUploads(ctx)
	return s, nil
}

func (s *Server) openFiles() (err error) {
	cfg := s.cfg
	if s.staging, err = newFileBackend(cfg.StorageDir, cfg.StorageBucket); err != nil {
		return err
	}
	switch cfg.StorageBackend {
	case "", "file":
		s.files = s.staging
	case "s3":
		s.files, err = newS3Backend(cfg)
	default:
		err = fmt.Errorf("unknown STORAGE_BACKEND %q", cfg.StorageBackend)
	}
	return err
}

// background detaches work from the request that caused it.
func (s *Server) background(ctx context.Context, fn func(context.Context)) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
	go func() { defer cancel(); fn(ctx) }()
}
