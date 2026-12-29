package realtime

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The files are the SQL of Realtime's Ecto migrations, one file per version.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// The result of all migrations for a new database, per PostgreSQL version.
//
//go:embed schema/*.sql
var schemaFiles embed.FS

// migrate applies the pending migrations of the realtime schema. The versions
// are recorded like Ecto does, so a database that was set up by the official
// Realtime is accepted as it is, and the other way round.
func migrate(ctx context.Context, conn *pgx.Conn) error {
	files, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return err
	}
	// Several servers may start at the same time.
	if _, err := conn.Exec(ctx, "select pg_advisory_lock($1, 0)", lockClass); err != nil {
		return err
	}
	defer conn.Exec(context.WithoutCancel(ctx), "select pg_advisory_unlock($1, 0)", lockClass)

	var table *string
	if err := conn.QueryRow(ctx, "select to_regclass('realtime.schema_migrations')::text").Scan(&table); err != nil {
		return err
	}
	if table == nil {
		major := conn.PgConn().ParameterStatus("server_version")
		if i := strings.IndexFunc(major, func(r rune) bool { return r < '0' || r > '9' }); i > 0 {
			major = major[:i]
		}
		if sql, err := schemaFiles.ReadFile("schema/" + major + ".sql"); err == nil {
			_, err := conn.PgConn().Exec(ctx, "begin;\n"+string(sql)+"\n;commit;reset all;").ReadAll()
			if err == nil {
				return nil
			}
			// The original goes on with the single migrations as well.
			slog.Warn("could not load the realtime schema at once", "error", err)
			conn.Exec(ctx, "rollback")
			conn.Exec(ctx, "reset all")
		}
		if _, err := conn.PgConn().Exec(ctx, `
			create schema if not exists realtime;
			create table realtime.schema_migrations (version bigint not null, inserted_at timestamp(0) without time zone default now(), primary key (version))`).ReadAll(); err != nil {
			return err
		}
	}
	rows, _ := conn.Query(ctx, "select version from realtime.schema_migrations")
	versions, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	done := map[int64]bool{}
	for _, v := range versions {
		done[v] = true
	}
	for _, f := range files {
		num, _, _ := strings.Cut(f.Name(), "_")
		version, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return err
		}
		if done[version] {
			continue
		}
		sql, err := migrationFiles.ReadFile("migrations/" + f.Name())
		if err != nil {
			return err
		}
		script := "begin;\n" + string(sql) + "\n;insert into realtime.schema_migrations (version, inserted_at) values (" + num + ", timezone('utc', now()));\ncommit;"
		if _, err := conn.PgConn().Exec(ctx, script).ReadAll(); err != nil {
			conn.Exec(ctx, "rollback")
			return fmt.Errorf("migration %s: %w", f.Name(), err)
		}
	}
	return nil
}
