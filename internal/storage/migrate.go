package storage

import (
	"context"
	"crypto/sha1"
	"embed"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The SQL files are copied unchanged from supabase/storage migrations/tenant
// (Apache-2.0): their hashes must match the ones an existing database holds.
//
//go:embed migrations/*.sql
var migrationFS embed.FS

type migration struct {
	id              int
	name, sql, hash string
}

// createMigrations is migration 0, which postgres-migrations adds by itself.
const createMigrations = `CREATE TABLE IF NOT EXISTS migrations (
  id integer PRIMARY KEY,
  name varchar(100) UNIQUE NOT NULL,
  hash varchar(40) NOT NULL, -- sha1 hex encoded hash of the file name and contents, to ensure it hasn't been altered since applying the migration
  executed_at timestamp DEFAULT current_timestamp
);
`

const migrationLock = "-8525285245963000605"

var (
	migrationName   = regexp.MustCompile(`^(-?\d+)[-_]?(.*)\.sql$`)
	concurrentIndex = regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+CONCURRENTLY\s+(?:IF\s+NOT\s+EXISTS\s+)?"?([A-Za-z0-9_]+)"?\s+ON\s+(?:ONLY\s+)?([A-Za-z0-9_."]+)`)
)

func loadMigrations() ([]migration, error) {
	add := func(file, sql string) (migration, error) {
		m := migrationName.FindStringSubmatch(file)
		if m == nil {
			return migration{}, fmt.Errorf("migration file name %q", file)
		}
		id, _ := strconv.Atoi(m[1])
		sum := sha1.Sum([]byte(file + sql))
		return migration{id, m[2], sql, hex.EncodeToString(sum[:])}, nil
	}
	first, _ := add("0_create-migrations-table.sql", createMigrations)
	list := []migration{first}
	files, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		b, err := migrationFS.ReadFile("migrations/" + f.Name())
		if err != nil {
			return nil, err
		}
		m, err := add(f.Name(), string(b))
		if err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
	for i, m := range list {
		if m.id != i {
			return nil, fmt.Errorf("migration %d is missing", i)
		}
	}
	return list, nil
}

// migrate brings storage.* up to date the way the original does, so either
// server can take the database over from the other.
func migrate(ctx context.Context, dsn string) error {
	list, err := loadMigrations()
	if err != nil {
		return err
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	cfg.RuntimeParams["search_path"] = "storage,public,extensions"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	exec := func(sql string) error { _, err := conn.PgConn().Exec(ctx, sql).ReadAll(); return err }

	if err := exec("SET statement_timeout TO '12h'"); err != nil {
		return err
	}
	for try := 1; ; try++ {
		var ok bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock("+migrationLock+")").Scan(&ok); err != nil {
			return err
		}
		if ok {
			break
		}
		if try > 100 {
			return fmt.Errorf("another server is migrating the storage schema")
		}
		time.Sleep(time.Duration(min(20*try, 1000)) * time.Millisecond)
	}
	defer func() { _ = exec("SELECT pg_advisory_unlock(" + migrationLock + ")") }()

	if _, err := conn.Exec(ctx, `SELECT set_config('storage.install_roles','false',false),
		set_config('storage.multitenant','false',false),
		set_config('storage.anon_role','anon',false),
		set_config('storage.authenticated_role','authenticated',false),
		set_config('storage.service_role','service_role',false),
		set_config('storage.super_user','postgres',false),
		set_config('storage.iceberg_default_shard','',false),
		set_config('storage.iceberg_shards','{}',false),
		set_config('storage.vector_bucket_provider','s3',false)`); err != nil {
		return err
	}

	applied := map[int]string{}
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT to_regclass('storage.migrations') IS NOT NULL").Scan(&exists); err != nil {
		return err
	}
	if exists {
		if applied, err = appliedMigrations(ctx, conn, list); err != nil {
			return err
		}
	} else if err := exec("CREATE SCHEMA IF NOT EXISTS storage"); err != nil {
		return err
	}
	// Like the original, continue after the newest one that ran.
	next := 0
	for id := range applied {
		next = max(next, id+1)
	}
	if next >= len(list) {
		return nil
	}
	for _, m := range list[next:] {
		if err := runMigration(ctx, conn, m); err != nil {
			return fmt.Errorf("storage migration %d %s: %w", m.id, m.name, err)
		}
	}
	slog.Info("storage migrations applied", "from", next, "to", len(list)-1)
	return nil
}

// appliedMigrations reads the ledger, refreshing hashes of files that were
// reworded upstream after this database ran them.
func appliedMigrations(ctx context.Context, conn *pgx.Conn, list []migration) (map[int]string, error) {
	rows, err := conn.Query(ctx, "SELECT id, name, hash FROM storage.migrations ORDER BY id")
	if err != nil {
		return nil, err
	}
	type row struct {
		ID         int
		Name, Hash string
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return nil, err
	}
	// Databases older than the storage-schema migration have pathtoken-column
	// as id 2; everything from there on moved by one.
	if len(got) > 2 && got[2].Name == "pathtoken-column" {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, "DELETE FROM storage.migrations WHERE id >= 2"); err != nil {
			return nil, err
		}
		for i := 2; i <= len(got) && i < len(list); i++ {
			if _, err := tx.Exec(ctx, "INSERT INTO storage.migrations (id,name,hash) VALUES ($1,$2,$3)",
				list[i].id, list[i].name, list[i].hash); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		got = append(got, row{ID: len(got)})
		for i := range got {
			if i < len(list) {
				got[i].Hash = list[i].hash
			}
		}
	}
	applied := map[int]string{}
	for _, r := range got {
		applied[r.ID] = r.Name
		if r.ID >= 0 && r.ID < len(list) && r.Hash != list[r.ID].hash {
			if _, err := conn.Exec(ctx, "UPDATE storage.migrations SET hash=$1, name=$2 WHERE id=$3",
				list[r.ID].hash, list[r.ID].name, r.ID); err != nil {
				return nil, err
			}
		}
	}
	return applied, nil
}

func runMigration(ctx context.Context, conn *pgx.Conn, m migration) error {
	sql := m.sql
	switch {
	case strings.Contains(sql, "-- postgres-migrations ignore"):
		sql = "SELECT 1;"
	case strings.Contains(sql, "-- storage-migrations generate-sql"):
		if err := conn.QueryRow(ctx, sql, pgx.QueryExecModeSimpleProtocol).Scan(&sql); err != nil {
			return err
		}
	}
	noTx := strings.Contains(sql, "-- postgres-migrations disable-transaction")
	// An interrupted CREATE INDEX CONCURRENTLY leaves an invalid index that
	// IF NOT EXISTS would keep.
	for _, ix := range concurrentIndex.FindAllStringSubmatch(sql, -1) {
		var bad bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
			WHERE c.relname=$1 AND i.indrelid=to_regclass($2) AND NOT i.indisvalid)`, ix[1], ix[2]).Scan(&bad); err != nil {
			return err
		}
		if bad {
			if _, err := conn.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS storage."+pgx.Identifier{ix[1]}.Sanitize()); err != nil {
				return err
			}
		}
	}
	exec := func(sql string) error { _, err := conn.PgConn().Exec(ctx, sql).ReadAll(); return err }
	ledger := func() error {
		_, err := conn.Exec(ctx, "INSERT INTO storage.migrations (id,name,hash) VALUES ($1,$2,$3)", m.id, m.name, m.hash)
		return err
	}
	if noTx {
		if err := exec(sql); err != nil {
			return err
		}
		return ledger()
	}
	if err := exec("START TRANSACTION"); err != nil {
		return err
	}
	err := exec(sql)
	if err == nil {
		err = ledger()
	}
	if err != nil {
		_ = exec("ROLLBACK")
		return err
	}
	return exec("COMMIT")
}
