// Package db opens the PostgreSQL pools, one per Supabase role.
package db

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Open connects lazily and keeps no idle connections beyond a minute, which
// matters because every PostgreSQL connection is a process.
func Open(ctx context.Context, dsn string, max int32) (*pgxpool.Pool, error) {
	c, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	c.MaxConns, c.MinConns = max, 0
	c.MaxConnIdleTime = time.Minute
	c.MaxConnLifetime = 30 * time.Minute
	return pgxpool.NewWithConfig(ctx, c)
}

// Wait blocks until the server answers, for up to d.
func Wait(ctx context.Context, p *pgxpool.Pool, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		err := p.Ping(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("database is not reachable: %w", err)
		case <-time.After(500 * time.Millisecond):
		}
	}
}
