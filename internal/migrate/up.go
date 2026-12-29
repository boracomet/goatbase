// Package migrate applies supabase/migrations with the same history table as
// the Supabase CLI, and imports a whole Supabase project.
package migrate

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type File struct{ Version, Name, Path string }

var (
	fileName = regexp.MustCompile(`^([0-9]+)_(.*)\.sql$`)
	oldInit  = regexp.MustCompile(`^([0-9]{14})_init\.sql$`)
)

// Local lists <version>_<name>.sql files in version order.
func Local(dir string, out io.Writer) ([]File, error) {
	list, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []File
	for i, e := range list {
		if e.IsDir() {
			continue
		}
		m := fileName.FindStringSubmatch(e.Name())
		if o := oldInit.FindStringSubmatch(e.Name()); i == 0 && o != nil && o[1] < "20211209000000" || m == nil {
			fmt.Fprintf(out, "Skipping migration %s... (file name must match pattern \"<timestamp>_name.sql\")\n", e.Name())
			continue
		}
		files = append(files, File{m[1], m[2], filepath.Join(dir, e.Name())})
	}
	slices.SortStableFunc(files, func(a, b File) int { return cmp.Compare(a.Version, b.Version) })
	return files, nil
}

// Applied lists the recorded versions; a database without history has none.
func Applied(ctx context.Context, c *pgx.Conn) ([]string, error) {
	rows, err := c.Query(ctx, `select version from supabase_migrations.schema_migrations`)
	if err != nil {
		return nil, missing(err)
	}
	v, err := pgx.CollectRows(rows, pgx.RowTo[string])
	slices.Sort(v)
	return v, missing(err)
}

func missing(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42P01" {
		return nil
	}
	return err
}

// Pending compares both sides. Versions that exist only in the database, and
// local files older than the newest applied one, need the user's attention.
func Pending(files []File, applied []string, all bool) ([]File, error) {
	var todo, late []File
	left := slices.Clone(applied)
	for _, f := range files {
		if i := slices.Index(left, f.Version); i >= 0 {
			left = slices.Delete(left, i, i+1)
			continue
		}
		todo = append(todo, f)
		if len(applied) > 0 && f.Version < applied[len(applied)-1] {
			late = append(late, f)
		}
	}
	if len(left) > 0 {
		return nil, fmt.Errorf("the database has migrations that are not in this directory: %s", strings.Join(left, ", "))
	}
	if len(late) > 0 && !all {
		names := make([]string, len(late))
		for i, f := range late {
			names[i] = filepath.Base(f.Path)
		}
		return nil, fmt.Errorf("these files are older than the last applied migration, use -include-all to apply them: %s", strings.Join(names, ", "))
	}
	return todo, nil
}

const historyTable = `create schema if not exists supabase_migrations;
create table if not exists supabase_migrations.schema_migrations (version text not null primary key);
alter table supabase_migrations.schema_migrations add column if not exists statements text[];
alter table supabase_migrations.schema_migrations add column if not exists name text;
create table if not exists supabase_migrations.seed_files (path text not null primary key, hash text not null);`

// Prepare creates the history tables.
func Prepare(ctx context.Context, c *pgx.Conn) error {
	_, err := c.PgConn().Exec(ctx, "begin; set local lock_timeout = '4s'; "+historyTable+" commit").ReadAll()
	if err != nil {
		c.PgConn().Exec(ctx, "rollback").ReadAll()
	}
	return err
}

// Apply runs one file in a transaction and records it. Statements PostgreSQL
// refuses in a transaction run on their own, as with the CLI.
func Apply(ctx context.Context, c *pgx.Conn, f File) error {
	b, err := os.ReadFile(f.Path)
	if err != nil {
		return err
	}
	text := strings.TrimPrefix(string(b), "\ufeff")
	stmts := Split(text)
	line, _, _ := strings.Cut(text, "\n")
	free := strings.TrimSuffix(line, "\r") == "-- pg-delta: transaction=false" || slices.ContainsFunc(stmts, controlsTx)
	err = script(ctx, c, stmts, free, `insert into supabase_migrations.schema_migrations(version, name, statements) values($1, $2, $3)`, f.Version, f.Name, stmts)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(f.Path), err)
	}
	return nil
}

func script(ctx context.Context, c *pgx.Conn, stmts []string, free bool, record string, args ...any) (err error) {
	exec := func(q string) error { _, err := c.PgConn().Exec(ctx, q).ReadAll(); return err }
	if err := exec("reset all"); err != nil {
		return err
	}
	open := false
	defer func() {
		if err != nil {
			exec("rollback")
		}
	}()
	toggle := func(want bool) error {
		if want == open || free {
			return nil
		}
		open = want
		if want {
			return exec("begin")
		}
		return exec("commit")
	}
	for i, q := range stmts {
		if err := toggle(!outsideTx(q)); err != nil {
			return err
		}
		if err := exec(q); err != nil {
			return explain(err, i, q)
		}
	}
	if err := toggle(true); err != nil {
		return err
	}
	if _, err := c.Exec(ctx, record, args...); err != nil {
		return err
	}
	return toggle(false)
}

func explain(err error, i int, q string) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return err
	}
	s := pe.Message + " (SQLSTATE " + pe.Code + ")"
	for _, x := range []string{pe.Detail, pe.Hint} {
		if x != "" {
			s += "\n" + x
		}
	}
	return fmt.Errorf("%s\nAt statement %d: %s", s, i, near(q, int(pe.Position)))
}

// near shows the lines around a character position.
func near(q string, pos int) string {
	r := []rune(q)
	if pos < 1 || pos > len(r) {
		pos = 1
	}
	from, to := pos-1, pos-1
	for n := 0; from > 0; from-- {
		if r[from-1] == '\n' {
			if n++; n > 2 {
				break
			}
		}
	}
	for n := 0; to < len(r); to++ {
		if r[to] == '\n' {
			if n++; n > 3 {
				break
			}
		}
	}
	if to-from > 1200 {
		from, to = max(from, pos-600), min(to, pos+600)
	}
	return string(r[from:to])
}

// Seed runs a seed file once; a changed file only updates the recorded hash,
// as "supabase db push --include-seed" does.
func Seed(ctx context.Context, c *pgx.Conn, path, name string, out io.Writer) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	hash, old := hex.EncodeToString(sum[:]), ""
	err = c.QueryRow(ctx, `select hash from supabase_migrations.seed_files where path = $1`, name).Scan(&old)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if old == hash {
		return nil
	}
	stmts := Split(string(b))
	if old != "" {
		stmts = nil
		fmt.Fprintf(out, "Updating seed hash to %s...\n", name)
	} else {
		fmt.Fprintf(out, "Seeding data from %s...\n", name)
	}
	return script(ctx, c, stmts, false, `insert into supabase_migrations.seed_files(path, hash) values($1, $2) on conflict (path) do update set hash = excluded.hash`, name, hash)
}
