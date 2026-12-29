package studio

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	maxResultRows  = 10000
	maxResultBytes = 32 << 20
)

func (s *Studio) sqlRoutes(p *gin.RouterGroup) {
	p.GET("/sql", func(c *gin.Context) { c.Redirect(http.StatusTemporaryRedirect, base+"/sql/new") })
	p.GET("/sql/:id", s.sqlPage)
	p.POST("/_/query", s.runQuery)
	p.POST("/_/snippets/:name", func(c *gin.Context) {
		r, err := s.saveSnippet(c)
		reply(c, r, err)
	})
	p.GET("/_/snippets/:name", func(c *gin.Context) {
		f, err := s.snippetFile(c.Param("name"))
		if err != nil {
			reply(c, nil, err)
			return
		}
		b, err := os.ReadFile(f)
		if err != nil {
			reply(c, nil, errNotFound)
			return
		}
		c.JSON(http.StatusOK, gin.H{"sql": string(b)})
	})
}

func (s *Studio) snippetDir() string { return s.cfg.SnippetsDir }

var snippetName = regexp.MustCompile(`^[\p{L}\p{N}_][\p{L}\p{N}_ .,()+-]{0,119}$`)

// snippetFile maps a name to a file; the pattern has no path separators.
func (s *Studio) snippetFile(name string) (string, error) {
	if !snippetName.MatchString(name) {
		return "", errors.New("Use letters, numbers, spaces and . , _ - ( ) + in the name.")
	}
	return filepath.Join(s.snippetDir(), name+".sql"), nil
}

func (s *Studio) snippets() []string {
	var out []string
	e, _ := os.ReadDir(s.snippetDir())
	for _, f := range e {
		if n, ok := strings.CutSuffix(f.Name(), ".sql"); ok && !f.IsDir() && snippetName.MatchString(n) {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return out
}

func (s *Studio) sqlPage(c *gin.Context) {
	id, d := c.Param("id"), row{"snippets": s.snippets(), "name": "", "sql": "", "list": nil}
	p := &Page{Title: "SQL Editor", Section: "SQL Editor", Rail: "SQL Editor", Side: true, Data: d}
	switch id {
	case "new":
		d["sql"] = c.Query("content")
	case "templates", "examples":
		if d["list"], d["kind"] = sqlSamples[id], id; s.lite != nil {
			d["list"] = liteSamples[id]
		}
	default:
		f, err := s.snippetFile(id)
		if err == nil {
			var b []byte
			if b, err = os.ReadFile(f); err == nil {
				d["name"], d["sql"], p.Title = id, string(b), id
			}
		}
		if err != nil {
			c.Status(http.StatusNotFound)
			s.render(c, "notfound", &Page{Title: "Page not found", Rail: "SQL Editor"})
			return
		}
	}
	s.render(c, "sql", p)
}

func (s *Studio) saveSnippet(c *gin.Context) (result, error) {
	var in struct{ Op, SQL, To string }
	if err := c.ShouldBindJSON(&in); err != nil {
		return nil, err
	}
	f, err := s.snippetFile(c.Param("name"))
	if err != nil {
		return nil, err
	}
	switch in.Op {
	case "delete":
		if err := os.Remove(f); err != nil {
			return nil, errNotFound
		}
		return result{"message": "Query deleted", "redirect": base + "/sql/new"}, nil
	case "rename":
		to, err := s.snippetFile(in.To)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(to); err == nil {
			return nil, errors.New("A query with this name exists already.")
		}
		return result{"message": "Query renamed", "redirect": base + "/sql/" + in.To}, os.Rename(f, to)
	case "save":
		if err := os.MkdirAll(s.snippetDir(), 0o755); err != nil {
			return nil, err
		}
		tmp, err := os.CreateTemp(s.snippetDir(), ".save-*")
		if err != nil {
			return nil, err
		}
		_, err = tmp.WriteString(in.SQL)
		if err = errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err == nil {
			err = os.Rename(tmp.Name(), f)
		}
		if err != nil {
			os.Remove(tmp.Name())
		}
		return result{}, err
	}
	return nil, errors.New("unknown operation")
}

var (
	sqlComments = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/`)
	isSelect    = regexp.MustCompile(`(?i)^\s*(select|table|values)\b`)
	hasLimit    = regexp.MustCompile(`(?i)\b(limit|fetch|into|for\s+(update|share|no\s+key|key))\b`)
)

// limited adds a row limit to a single plain query, as the original does.
func limited(sql, limit string) string {
	n := oid(limit)
	q := strings.TrimSpace(sqlComments.ReplaceAllString(sql, " "))
	q = strings.TrimRight(q, "; \n\t")
	if n == 0 || strings.Contains(q, ";") || !isSelect.MatchString(q) || hasLimit.MatchString(q) || strings.Contains(sql, "$$") {
		return sql
	}
	return strings.TrimRight(sql, "; \n\t") + "\nlimit " + limit
}

func (s *Studio) runQuery(c *gin.Context) {
	var in struct{ SQL, Role, Sub, Limit string }
	if err := c.ShouldBindJSON(&in); err != nil {
		reply(c, nil, err)
		return
	}
	if in.Role == "" {
		in.Role = "postgres"
	}
	ctx, cancel := context.WithTimeout(c, 5*time.Minute)
	defer cancel()
	if s.lite != nil {
		s.liteQuery(c, ctx, limited(in.SQL, in.Limit))
		return
	}
	db, err := s.session(ctx, in.Role, in.Sub)
	if err != nil {
		reply(c, nil, err)
		return
	}
	defer func() { // a closed page stops its query
		x, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if ctx.Err() != nil {
			db.PgConn().CancelRequest(x)
		}
		db.Close(x)
	}()
	start := time.Now()
	sql := in.SQL
	if limit := limited(in.SQL, in.Limit); limit != in.SQL && oid(in.Limit) > 0 {
		sql = limit
	}
	out := result{"columns": []string{}, "rows": [][]*string{}}
	size, cut := 0, false
	m := db.PgConn().Exec(ctx, sql)
	for m.NextResult() {
		r := m.ResultReader()
		var cols []string
		for _, f := range r.FieldDescriptions() {
			cols = append(cols, f.Name)
		}
		rows := [][]*string{}
		for r.NextRow() {
			if len(rows) >= maxResultRows || size > maxResultBytes {
				cut = true
				continue
			}
			line := make([]*string, len(cols))
			for i, v := range r.Values() {
				if v != nil {
					x := string(v)
					line[i], size = &x, size+len(x)
				}
			}
			rows = append(rows, line)
		}
		tag, err := r.Close()
		if err != nil {
			break
		}
		if cols != nil {
			out["columns"], out["rows"] = cols, rows
		} else {
			out["columns"], out["rows"] = []string{}, [][]*string{}
		}
		out["tag"] = tag.String()
	}
	if err := m.Close(); err != nil {
		e := gin.H{"message": message(err)}
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			e["code"], e["position"] = pg.Code, pg.Position
		}
		c.JSON(http.StatusBadRequest, e)
		return
	}
	out["ms"], out["cut"] = time.Since(start).Milliseconds(), cut
	c.JSON(http.StatusOK, out)
}

type sample struct{ Title, Text, SQL string }

var sqlSamples = map[string][]sample{
	"templates": {
		{"Create table", "Basic table template. Change \"table_name\" to the name you prefer.", "create table table_name (\n  id bigint generated by default as identity primary key,\n  inserted_at timestamptz default now() not null,\n  data jsonb,\n  name text\n);"},
		{"Add view", "Template to add a view. Make sure to change the table and column names.", "create view countries_view with (security_invoker = on) as\nselect id, continent\nfrom countries;"},
		{"Add column", "Template to add a column.", "alter table table_name\nadd column new_column_name data_type;"},
		{"Add comments", "Templates to add a comment to a table or a column.", "comment on table table_name is 'Table description';\ncomment on column table_name.column_name is 'Column description';"},
		{"Show extensions", "Get a list of extensions in your database and their status.", "select name, comment, default_version, installed_version\nfrom pg_available_extensions\norder by name asc;"},
		{"Show active connections", "Get the number of active and remaining connections.", "select\n  current_setting('max_connections')::int as max_conn,\n  count(*) as used\nfrom pg_stat_activity;"},
		{"Automatically update timestamps", "Update a column timestamp on every update.", "create extension if not exists moddatetime schema extensions;\n\ncreate trigger handle_updated_at before update on table_name\n  for each row execute procedure extensions.moddatetime (updated_at);"},
		{"Increment field value", "Update a field with incrementing value.", "create function increment(row_id int)\nreturns void language sql as\n$$\n  update table_name\n  set field_name = field_name + 1\n  where id = row_id;\n$$;"},
		{"pg_stat_statements report", "Select from pg_stat_statements and view recent queries.", "select auth.rolname, statements.query, statements.calls,\n  statements.total_exec_time + statements.total_plan_time as total_time,\n  statements.mean_exec_time + statements.mean_plan_time as mean_time\nfrom pg_stat_statements as statements\n  inner join pg_authid as auth on statements.userid = auth.oid\norder by total_time desc\nlimit 100;"},
	},
	"examples": {
		{"Todo list", "Build a basic todo list with Row Level Security.", "create table todos (\n  id bigint generated by default as identity primary key,\n  user_id uuid references auth.users not null,\n  task text check (char_length(task) > 3),\n  is_complete boolean default false,\n  inserted_at timestamptz default now() not null\n);\nalter table todos enable row level security;\ncreate policy \"Individuals can view their own todos.\" on todos for select to authenticated\n  using ((select auth.uid()) = user_id);\ncreate policy \"Individuals can create todos.\" on todos for insert to authenticated\n  with check ((select auth.uid()) = user_id);\ncreate policy \"Individuals can update their own todos.\" on todos for update to authenticated\n  using ((select auth.uid()) = user_id);\ncreate policy \"Individuals can delete their own todos.\" on todos for delete to authenticated\n  using ((select auth.uid()) = user_id);"},
		{"User management", "Sets up a public profiles table which you can access with your API.", "create table profiles (\n  id uuid references auth.users on delete cascade not null primary key,\n  updated_at timestamptz,\n  username text unique,\n  full_name text,\n  avatar_url text,\n  constraint username_length check (char_length(username) >= 3)\n);\nalter table profiles enable row level security;\ncreate policy \"Public profiles are viewable by everyone.\" on profiles for select using (true);\ncreate policy \"Users can insert their own profile.\" on profiles for insert to authenticated\n  with check ((select auth.uid()) = id);\ncreate policy \"Users can update own profile.\" on profiles for update to authenticated\n  using ((select auth.uid()) = id);\n\ncreate function public.handle_new_user() returns trigger\nlanguage plpgsql security definer set search_path = '' as $$\nbegin\n  insert into public.profiles (id, full_name, avatar_url)\n  values (new.id, new.raw_user_meta_data->>'full_name', new.raw_user_meta_data->>'avatar_url');\n  return new;\nend;\n$$;\ncreate trigger on_auth_user_created after insert on auth.users\n  for each row execute procedure public.handle_new_user();"},
	},
}
