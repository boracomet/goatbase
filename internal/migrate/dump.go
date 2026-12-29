package migrate

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// The schema and role lists and the line rules below are those of "supabase
// db dump" (MIT, see NOTICE), so an import carries over what the official
// restore guide does.
const (
	managed       = `information_schema|pg_*|_analytics|_realtime|_supavisor|auth|etl|extensions|pgbouncer|realtime|storage|supabase_functions|supabase_migrations|cron|dbdev|graphql|graphql_public|net|pgmq|pgsodium|pgsodium_masks|pgtle|repack|tiger|tiger_data|timescaledb_*|_timescaledb_*|topology|vault`
	noData        = `information_schema|pg_*|graphql|graphql_public|pgsodium|pgsodium_masks|pgtle|repack|tiger|tiger_data|timescaledb_*|_timescaledb_*|topology|vault|etl|extensions|pgbouncer|realtime|supabase_migrations|_analytics|_realtime|_supavisor|cron|net`
	reservedRoles = `anon|authenticated|authenticator|cli_login_.*|dashboard_user|pgbouncer|postgres|service_role|supabase_.*|pgsodium_keyholder|pgsodium_keyiduser|pgsodium_keymaker|pgtle_admin`
	roleSettings  = `pgaudit.*|pgrst.*|session_replication_role|statement_timeout|track_io_timing`
)

var skipTables = []string{"auth.schema_migrations", "storage.migrations", "supabase_functions.migrations", "storage.buckets_vectors", "storage.vector_indexes", "storage.buckets_analytics"}

type rule struct {
	re *regexp.Regexp
	to string
}

func rules(list ...string) (out []rule) {
	for i := 0; i < len(list); i += 2 {
		out = append(out, rule{regexp.MustCompile(list[i]), list[i+1]})
	}
	return
}

const off = "-- $0"

var schemaRules = rules(
	`^\\(un)?restrict .*$`, off,
	`^CREATE SCHEMA "`, `CREATE SCHEMA IF NOT EXISTS "`,
	`^CREATE TABLE "`, `CREATE TABLE IF NOT EXISTS "`,
	`^CREATE SEQUENCE "`, `CREATE SEQUENCE IF NOT EXISTS "`,
	`^CREATE VIEW "`, `CREATE OR REPLACE VIEW "`,
	`^CREATE FUNCTION "`, `CREATE OR REPLACE FUNCTION "`,
	`^CREATE TRIGGER "`, `CREATE OR REPLACE TRIGGER "`,
	`^CREATE PUBLICATION "supabase_realtime`, off,
	`^CREATE EVENT TRIGGER `, off,
	`^         WHEN TAG IN `, off,
	`^   EXECUTE FUNCTION `, off,
	`^ALTER EVENT TRIGGER `, off,
	`^ALTER PUBLICATION "supabase_realtime_`, off,
	`^ALTER FOREIGN DATA WRAPPER (.+) OWNER TO `, off,
	`^ALTER DEFAULT PRIVILEGES FOR ROLE "supabase_admin"`, off,
	`^GRANT ALL ON FOREIGN DATA WRAPPER (.+) TO "postgres" WITH GRANT OPTION`, off,
	`^(GRANT|REVOKE) (.+) ON [A-Z ]+ "(`+managed+`)"[. ]`, off,
	`^(CREATE EXTENSION IF NOT EXISTS "pg_tle").+`, `$1;`,
	`^(CREATE EXTENSION IF NOT EXISTS "pgsodium").+`, `$1;`,
	`^(CREATE EXTENSION IF NOT EXISTS "pgmq").+`, `$1;`,
	`^COMMENT ON EXTENSION (.+)`, off,
	`^CREATE POLICY "cron_job_`, off,
	`^ALTER TABLE "cron"`, off,
	`^SET transaction_timeout = 0;`, off,
)

var roleRules = rules(
	`^GRANT [A-Z ,]+ ON PARAMETER ".*" TO "(`+reservedRoles+`)"([ ;]|$)`, off,
	`^\\(un)?restrict .*$`, off,
	`^CREATE ROLE "(`+reservedRoles+`)"`, off,
	`^ALTER ROLE "(`+reservedRoles+`)"`, off,
	` (NOSUPERUSER|NOREPLICATION)`, ``,
	`^-- (.* SET "(`+roleSettings+`)" .*)`, `$1`,
	`GRANT ".*" TO "(`+reservedRoles+`)"`, off,
)

func rewrite(sql string, list []rule) string {
	lines := strings.Split(sql, "\n")
	for i, l := range lines {
		for _, r := range list {
			l = r.re.ReplaceAllString(l, r.to)
		}
		lines[i] = l
	}
	return strings.Join(lines, "\n")
}

// ownObjects picks what a user added to the tables of Auth, Storage and
// Realtime: policies, and triggers that call the user's own functions.
func ownObjects(sql string) (out []string) {
	for _, q := range Split(sql) {
		q = strings.TrimSpace(q[skipBlank(q, 0):])
		if strings.HasPrefix(q, "CREATE POLICY ") ||
			(strings.HasPrefix(q, "CREATE TRIGGER ") || strings.HasPrefix(q, "CREATE CONSTRAINT TRIGGER ")) &&
				!regexp.MustCompile(`EXECUTE FUNCTION "(auth|storage|realtime)"\.`).MatchString(q) {
			out = append(out, q)
		}
	}
	return
}

// eventTriggers picks the event triggers that call a function of the user.
func eventTriggers(sql string) (out []string) {
	own := map[string]bool{}
	create := regexp.MustCompile(`(?s)^CREATE EVENT TRIGGER ("(?:[^"]|"")+") .*EXECUTE FUNCTION "((?:[^"]|"")+)"\.`)
	alter := regexp.MustCompile(`^ALTER EVENT TRIGGER ("(?:[^"]|"")+") (DISABLE|ENABLE)`)
	system := regexp.MustCompile(`^(` + strings.NewReplacer("pg_*", "pg_.*", "timescaledb_*", "timescaledb_.*").Replace(managed) + `)$`)
	for _, q := range Split(sql) {
		q = strings.TrimSpace(q[skipBlank(q, 0):])
		if m := create.FindStringSubmatch(q); m != nil && !system.MatchString(m[2]) {
			own[m[1]] = true
			out = append(out, q)
		} else if m := alter.FindStringSubmatch(q); m != nil && own[m[1]] {
			out = append(out, q)
		}
	}
	return
}

// tool prepares pg_dump or pg_dumpall. The password goes through the
// environment, where other users of the machine cannot see it.
func tool(ctx context.Context, src *pgconn.Config, sslmode, name string, args ...string) (*exec.Cmd, *bytes.Buffer) {
	c := exec.CommandContext(ctx, name, append([]string{"--quote-all-identifiers", "--no-password", "--role", "postgres"}, args...)...)
	c.Env = append(os.Environ(), "PGHOST="+src.Host, fmt.Sprintf("PGPORT=%d", src.Port), "PGUSER="+src.User, "PGPASSWORD="+src.Password, "PGDATABASE="+src.Database, "PGSSLMODE="+sslmode)
	errs := &bytes.Buffer{}
	c.Stderr = errs
	return c, errs
}

func toolError(name string, err error, stderr *bytes.Buffer) error {
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("%s is not installed; install the PostgreSQL 17 client tools or run the import in the Docker image", name)
	}
	return fmt.Errorf("%s: %w\n%s", name, err, strings.TrimSpace(stderr.String()))
}

func capture(c *exec.Cmd, stderr *bytes.Buffer) (string, error) {
	out, err := c.Output()
	if err != nil {
		return "", toolError(c.Args[0], err, stderr)
	}
	return string(out), nil
}

var copyHead = regexp.MustCompile(`^COPY ("(?:[^"]|"")+"\."(?:[^"]|"")+") \((.*)\) FROM stdin;$`)

// target answers which columns of a table can be written here.
type target interface {
	columns(ctx context.Context, table string) (map[string]bool, error)
	exec(ctx context.Context, sql string) error
	copy(ctx context.Context, sql string, r io.Reader) (int64, error)
}

func isManaged(table string) bool {
	return regexp.MustCompile(`^"(auth|storage|supabase_functions)"\.`).MatchString(table)
}

// load replays a data-only dump. The managed schemas can be newer or older
// here than at the source: tables and columns unknown here are left out and
// reported, everything else must match.
func load(ctx context.Context, in io.Reader, t target, warn func(string, ...any)) (map[string]int64, error) {
	r := bufio.NewReaderSize(in, 1<<20)
	counts := map[string]int64{}
	var sql strings.Builder
	flush := func() error {
		q := sql.String()
		sql.Reset()
		var keep []string
		for _, s := range Split(q) {
			body := s[skipBlank(s, 0):]
			if m := regexp.MustCompile(`^SELECT pg_catalog\.setval\('("(?:auth|storage|supabase_functions)"\.[^']+)'`).FindStringSubmatch(body); m != nil {
				if c, err := t.columns(ctx, m[1]); err != nil {
					return err
				} else if c == nil {
					continue
				}
			}
			if !strings.HasPrefix(body, "SET transaction_timeout") {
				keep = append(keep, s)
			}
		}
		if len(keep) == 0 {
			return nil
		}
		return t.exec(ctx, strings.Join(keep, ";\n"))
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return counts, err
		}
		m := copyHead.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		if m == nil {
			if !strings.HasPrefix(line, `\restrict `) && !strings.HasPrefix(line, `\unrestrict `) {
				sql.WriteString(line)
			}
			if err == io.EOF {
				return counts, flush()
			}
			continue
		}
		if err := flush(); err != nil {
			return counts, err
		}
		cols := strings.Split(m[2], ", ")
		var keep []int // nil: all columns
		skip := false
		if isManaged(m[1]) {
			have, err := t.columns(ctx, m[1])
			if err != nil {
				return counts, err
			}
			var names, lost []string
			for i, c := range cols {
				if have[c] {
					keep, names = append(keep, i), append(names, c)
				} else {
					lost = append(lost, c)
				}
			}
			if skip = len(names) == 0; !skip {
				if len(lost) > 0 {
					warn("%s: this version does not have the columns %s, their values are left out", m[1], strings.Join(lost, ", "))
				}
				if len(names) == len(cols) {
					keep = nil
				}
				cols = names
			}
		}
		rows := &copyRows{r: r, keep: keep}
		if skip {
			if _, err := io.Copy(io.Discard, rows); err != nil {
				return counts, err
			}
			if rows.n > 0 {
				warn("%s does not exist here, %d rows are left out", m[1], rows.n)
			}
			continue
		}
		n, err := t.copy(ctx, "COPY "+m[1]+" ("+strings.Join(cols, ", ")+") FROM STDIN", rows)
		if err != nil {
			return counts, fmt.Errorf("%s: %w", m[1], err)
		}
		if !rows.done {
			return counts, fmt.Errorf("%s: the dump ended too early", m[1])
		}
		counts[m[1]] = n
	}
}

// copyRows reads the rows up to the closing "\." line.
type copyRows struct {
	r    *bufio.Reader
	keep []int
	buf  []byte
	n    int
	done bool
}

func (c *copyRows) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.done {
			return 0, io.EOF
		}
		line, err := c.r.ReadBytes('\n')
		if err != nil {
			return 0, io.ErrUnexpectedEOF
		}
		if string(line) == "\\.\n" {
			c.done = true
			continue
		}
		c.n++
		if c.keep != nil {
			f := bytes.Split(bytes.TrimSuffix(line, []byte("\n")), []byte("\t"))
			out := make([][]byte, len(c.keep))
			for i, k := range c.keep {
				if k >= len(f) {
					return 0, errors.New("a row has too few columns")
				}
				out[i] = f[k]
			}
			line = append(bytes.Join(out, []byte("\t")), '\n')
		}
		c.buf = line
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}
