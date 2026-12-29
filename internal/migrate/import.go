package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type Options struct {
	Source  string // connection string of the Supabase database
	Target  string
	RunCron bool // start the cron jobs at once; otherwise they arrive paused
	Force   bool // import into a database that already has data
	Out     io.Writer
}

const ownSchema = `n.nspname !~ '^(pg_|_timescaledb_|timescaledb_)' and n.nspname not in ('` // closed in userSchemas

var userSchemas = ownSchema + strings.Join(strings.Split(strings.NewReplacer("pg_*|", "", "|timescaledb_*|_timescaledb_*", "").Replace(managed), "|"), "','") + "')"

// Import copies roles, schema, data, users, policies, cron jobs, Vault secrets
// and the migration history of a Supabase project in one transaction: either
// everything arrives or nothing changes. The source is only read.
func Import(ctx context.Context, o Options) error {
	say := func(f string, a ...any) { fmt.Fprintf(o.Out, f+"\n", a...) }
	var warnings []string
	warn := func(f string, a ...any) { warnings = append(warnings, fmt.Sprintf(f, a...)) }

	sc, err := pgx.ParseConfig(o.Source)
	if err != nil {
		return errors.New("the source connection string is not valid") // the parser's error can quote it
	}
	if sc.Port == 6543 {
		return errors.New("port 6543 is the transaction pooler, which cannot be dumped; use the direct connection or the session pooler (port 5432)")
	}
	sc.RuntimeParams["search_path"] = "pg_catalog" // names come back schema-qualified
	sc.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	mode := sslmode(o.Source, sc.Host)
	src, err := pgx.ConnectConfig(ctx, sc)
	if err != nil {
		return fmt.Errorf("source database: %w", err)
	}
	defer src.Close(context.Background())
	dst, err := pgx.Connect(ctx, o.Target)
	if err != nil {
		return fmt.Errorf("target database: %w", err)
	}
	defer dst.Close(context.Background())

	say("Checking both databases...")
	if !o.Force {
		var n int
		err := dst.QueryRow(ctx, `select (select count(*) from auth.users) + (select count(*) from storage.buckets) +
			(select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace where c.relkind in ('r','p') and `+userSchemas+`)`).Scan(&n)
		if err != nil {
			return err
		}
		if n > 0 {
			return errors.New("this Gobibase already has tables, users or buckets; import into a new installation, or use -force to add to it")
		}
	}
	if err := checkExtensions(ctx, src, dst); err != nil {
		return err
	}

	say("Reading roles and schema...")
	run := func(name string, args ...string) (string, error) {
		c, e := tool(ctx, &sc.Config, mode, name, args...)
		return capture(c, e)
	}
	roles, err := run("pg_dumpall", "--roles-only", "--no-role-passwords", "--no-comments")
	if err != nil {
		return err
	}
	schema, err := run("pg_dump", "--schema-only", "--exclude-schema", managed)
	if err != nil {
		return err
	}
	inner, err := run("pg_dump", "--schema-only", "--schema", "auth|storage|realtime")
	if err != nil {
		return err
	}

	tx, err := dst.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	t := pgTarget{dst}
	say("Creating roles and schema...")
	for _, s := range []struct{ name, sql string }{
		// Only the source's own grants may apply to the imported objects.
		{"privileges", `alter default privileges for role postgres in schema public revoke all on tables from anon, authenticated, service_role;
			alter default privileges for role postgres in schema public revoke all on sequences from anon, authenticated, service_role;
			alter default privileges for role postgres in schema public revoke all on functions from anon, authenticated, service_role;`},
		{"roles", rewrite(roles, roleRules)},
		{"schema", rewrite(schema, schemaRules)},
	} {
		if err := t.exec(ctx, s.sql); err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
	}

	say("Copying data...")
	// Without triggers, so that rows arrive exactly as they are.
	if err := t.exec(ctx, "reset all; set session_replication_role = replica"); err != nil {
		return err
	}
	args := []string{"--data-only", "--exclude-schema", noData}
	for _, x := range skipTables {
		args = append(args, "--exclude-table", x)
	}
	c, stderr := tool(ctx, &sc.Config, mode, "pg_dump", args...)
	pipe, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return toolError("pg_dump", err, stderr)
	}
	counts, err := load(ctx, pipe, t, warn)
	if err != nil {
		c.Process.Kill()
		c.Wait()
		if s := strings.TrimSpace(stderr.String()); s != "" {
			err = fmt.Errorf("%w\n%s", err, s)
		}
		return fmt.Errorf("data: %w", err)
	}
	if err := c.Wait(); err != nil { // an incomplete dump must never be committed
		return toolError("pg_dump", err, stderr)
	}
	if err := t.exec(ctx, "reset all"); err != nil {
		return err
	}

	say("Copying policies, cron jobs, Vault secrets and the migration history...")
	// optional work must not end the transaction
	try := func(what, sql string, args ...any) bool {
		sp, err := tx.Begin(ctx)
		if err == nil {
			defer sp.Rollback(ctx)
			if _, err = sp.Exec(ctx, sql, args...); err == nil {
				err = sp.Commit(ctx)
			}
		}
		if err != nil {
			warn("%s was not copied: %v", what, err)
		}
		return err == nil
	}
	policies := 0
	for _, q := range ownObjects(inner) {
		line, _, _ := strings.Cut(q, "\n")
		if try(line, q) {
			policies++
		}
	}
	jobs, err := copyCron(ctx, src, try, o.RunCron)
	if err != nil {
		return err
	}
	secrets, err := copyVault(ctx, src, try)
	if err != nil {
		return err
	}
	versions, err := copyHistory(ctx, src, dst)
	if err != nil {
		return err
	}
	if err := t.exec(ctx, `notify pgrst, 'reload schema'; notify pgrst, 'reload config'`); err != nil {
		return err
	}
	views, err := column(ctx, src, `select c.oid::regclass::text from pg_class c join pg_namespace n on n.oid = c.relnamespace where c.relkind = 'm' and c.relispopulated and `+userSchemas+` order by c.oid`)
	if err != nil {
		return err
	}
	for _, v := range views { // a dump carries only their definition
		try("content of materialized view "+v, "refresh materialized view "+v)
	}
	// Last, so that they do not fire during the import.
	for _, q := range eventTriggers(schema) {
		line, _, _ := strings.Cut(q, "\n")
		try(line, q)
	}
	logins, err := column(ctx, dst, `select rolname from pg_roles where rolcanlogin and rolname !~ '^(pg_.*|`+reservedRoles+`)$'`)
	if err != nil {
		return err
	}
	if len(logins) > 0 {
		warn("passwords of database roles cannot be read; set them again for: %s", strings.Join(logins, ", "))
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	var rows int64
	names := make([]string, 0, len(counts))
	for k, n := range counts {
		if rows += n; n > 0 {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	say("\nImported %d rows into %d tables:", rows, len(names))
	for _, k := range names {
		say("  %-45s %d", strings.ReplaceAll(k, `"`, ""), counts[k])
	}
	say("Policies and triggers on Auth, Storage and Realtime tables: %d", policies)
	say("Vault secrets: %d", secrets)
	say("Applied migrations in the history: %d", versions)
	say("Cron jobs: %d", jobs)
	if jobs > 0 && !o.RunCron {
		say("  They are paused so that they do not run twice. Start them when the old project is off:\n  update cron.job set active = true;")
	}
	if len(warnings) > 0 {
		say("\nNeeds your attention:")
		for _, w := range warnings {
			say("  - %s", w)
		}
	}
	return nil
}

func sslmode(source, host string) string {
	if u, err := url.Parse(source); err == nil && u.Query().Get("sslmode") != "" {
		return u.Query().Get("sslmode")
	}
	if strings.HasSuffix(host, ".supabase.co") || strings.HasSuffix(host, ".supabase.com") {
		return "require"
	}
	return "prefer"
}

func column(ctx context.Context, c *pgx.Conn, q string) ([]string, error) {
	rows, err := c.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func checkExtensions(ctx context.Context, src, dst *pgx.Conn) error {
	want, err := column(ctx, src, `select extname::text from pg_extension order by 1`)
	if err != nil {
		return err
	}
	have, err := column(ctx, dst, `select name::text from pg_available_extensions`)
	if err != nil {
		return err
	}
	set := map[string]bool{}
	for _, x := range have {
		set[x] = true
	}
	var lost []string
	for _, x := range want {
		if !set[x] {
			lost = append(lost, x)
		}
	}
	if len(lost) > 0 {
		return fmt.Errorf("the source uses extensions that this PostgreSQL does not have: %s", strings.Join(lost, ", "))
	}
	return nil
}

type pgTarget struct{ c *pgx.Conn }

func (t pgTarget) columns(ctx context.Context, table string) (map[string]bool, error) {
	cols, err := column(ctx, t.c, `select quote_ident_all from (select '"' || replace(attname, '"', '""') || '"' as quote_ident_all from pg_catalog.pg_attribute
		where attrelid = pg_catalog.to_regclass('`+strings.ReplaceAll(table, "'", "''")+`') and attnum > 0 and not attisdropped and attgenerated = '') x`)
	if err != nil || len(cols) == 0 {
		return nil, err
	}
	m := map[string]bool{}
	for _, c := range cols {
		m[c] = true
	}
	return m, nil
}

func (t pgTarget) exec(ctx context.Context, sql string) error {
	_, err := t.c.PgConn().Exec(ctx, sql).ReadAll()
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		at := ""
		if pe.Position > 0 {
			at = "\nnear: " + near(sql, int(pe.Position))
		}
		return fmt.Errorf("%s (SQLSTATE %s) %s%s", pe.Message, pe.Code, pe.Detail, at)
	}
	return err
}

func (t pgTarget) copy(ctx context.Context, sql string, r io.Reader) (int64, error) {
	tag, err := t.c.PgConn().CopyFrom(ctx, r, sql)
	return tag.RowsAffected(), err
}

func exists(ctx context.Context, c *pgx.Conn, table string) (ok bool, err error) {
	err = c.QueryRow(ctx, `select to_regclass('`+table+`') is not null`).Scan(&ok)
	return
}

type attempt func(what, sql string, args ...any) bool

func copyCron(ctx context.Context, src *pgx.Conn, try attempt, run bool) (n int, err error) {
	if ok, err := exists(ctx, src, "cron.job"); !ok {
		return 0, err
	}
	type job struct {
		Name              *string
		Schedule, Command string
		Active            bool
	}
	rows, err := src.Query(ctx, `select jobname::text, schedule, command, active from cron.job order by jobid`)
	if err != nil {
		return 0, err
	}
	jobs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[job])
	for _, j := range jobs {
		call, args := `cron.schedule($2, $3)`, []any{j.Active && run, j.Schedule, j.Command}
		what := "cron job " + j.Command
		if j.Name != nil {
			call, args, what = `cron.schedule($2, $3, $4)`, []any{args[0], *j.Name, j.Schedule, j.Command}, "cron job "+*j.Name
		}
		if try(what, `select cron.alter_job(`+call+`, active := $1)`, args...) {
			n++
		}
	}
	return n, err
}

func copyVault(ctx context.Context, src *pgx.Conn, try attempt) (n int, err error) {
	if ok, err := exists(ctx, src, "vault.decrypted_secrets"); !ok {
		return 0, err
	}
	type secret struct {
		Name        *string
		Description string
		Value       *string
	}
	rows, err := src.Query(ctx, `select name, coalesce(description, ''), decrypted_secret from vault.decrypted_secrets order by created_at`)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[secret])
	for _, s := range list {
		name := "without a name"
		if s.Name != nil {
			name = *s.Name
		}
		if s.Value != nil && try("Vault secret "+name, `select vault.create_secret($1, $2, $3)`, *s.Value, s.Name, s.Description) {
			n++
		}
	}
	return n, err
}

func copyHistory(ctx context.Context, src, dst *pgx.Conn) (n int, err error) {
	if ok, err := exists(ctx, src, "supabase_migrations.schema_migrations"); !ok {
		return 0, err
	}
	if _, err := dst.PgConn().Exec(ctx, historyTable).ReadAll(); err != nil {
		return 0, err
	}
	for _, t := range []struct{ table, cols, key string }{{"schema_migrations", "version, name, statements", "version"}, {"seed_files", "path, hash", "path"}} {
		if ok, err := exists(ctx, src, "supabase_migrations."+t.table); err != nil {
			return n, err
		} else if !ok {
			continue
		}
		rows, err := src.Query(ctx, `select to_jsonb(x)::text from supabase_migrations.`+t.table+` x`)
		if err != nil {
			return n, err
		}
		list, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return n, err
		}
		for _, r := range list {
			if _, err := dst.Exec(ctx, `insert into supabase_migrations.`+t.table+`(`+t.cols+`) select `+t.cols+` from jsonb_populate_record(null::supabase_migrations.`+t.table+`, $1) on conflict (`+t.key+`) do nothing`, r); err != nil {
				return n, err
			}
		}
		if t.key == "version" {
			n = len(list)
		}
	}
	return n, nil
}
