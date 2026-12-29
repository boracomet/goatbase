package studio

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/gin-gonic/gin"
)

func (s *Studio) databaseMenu() []MenuGroup {
	d := base + "/database/"
	if s.lite != nil {
		return []MenuGroup{menu("Database Management", "Schema Visualizer", "/database/schemas", "Tables", "/database/tables", "Indexes", "/database/indexes"),
			menu("Access Control", "Policies", "/database/policies"), menu("Configuration", "Settings", "/database/settings")}
	}
	return []MenuGroup{
		{Title: "Database Management", Items: []MenuItem{
			{Name: "Schema Visualizer", Href: d + "schemas"}, {Name: "Tables", Href: d + "tables"},
			{Name: "Functions", Href: d + "functions"}, {Name: "Triggers", Href: d + "triggers"},
			{Name: "Enumerated Types", Href: d + "types"}, {Name: "Extensions", Href: d + "extensions"},
			{Name: "Indexes", Href: d + "indexes"}, {Name: "Publications", Href: d + "publications"}}},
		{Title: "Access Control", Items: []MenuItem{{Name: "Policies", Href: d + "policies"}, {Name: "Roles", Href: d + "roles"}}},
		{Title: "Configuration", Items: []MenuItem{{Name: "Settings", Href: d + "settings"}}},
		{Title: "Platform", Items: []MenuItem{{Name: "Migrations", Href: d + "migrations"}}},
	}
}

// view is one Database screen: its texts and the function that loads its data.
type view struct {
	title, desc, docs, width string
	load                     func(c *gin.Context, p *Page) (row, error)
}

type screen struct {
	name string
	view view
}

var errNotFound = errors.New("not found")

func (s *Studio) databaseRoutes(p *gin.RouterGroup) {
	docs := "https://supabase.com/docs/guides/database/"
	list := func(sql string) func(*gin.Context, *Page) (row, error) {
		return func(c *gin.Context, p *Page) (row, error) {
			r, err := s.rows(c, sql, p.Schema)
			return row{"rows": r}, err
		}
	}
	all := func(sql string) func(*gin.Context, *Page) (row, error) {
		return func(c *gin.Context, p *Page) (row, error) {
			r, err := s.rows(c, sql)
			return row{"rows": r}, err
		}
	}
	screens := map[string]screen{
		"tables":        {"tables", view{title: "Database Tables", load: s.pick(list(sqlTables), s.liteTables)}},
		"tables/:oid":   {"columns", view{load: s.loadColumns}},
		"functions":     {"functions", view{title: "Database Functions", docs: docs + "functions", load: list(sqlFunctions)}},
		"triggers/data": {"triggers", view{title: "Database Triggers", desc: "Execute actions automatically when database events occur", docs: docs + "postgres/triggers", load: list(sqlTriggers)}},
		"triggers/event": {"eventtriggers", view{title: "Database Triggers", desc: "Execute actions automatically when database events occur",
			docs: docs + "postgres/event-triggers", load: all(sqlEventTriggers)}},
		"types":             {"types", view{title: "Database Enumerated Types", desc: "Custom data types that you can use in your database tables or functions", load: list(sqlTypes)}},
		"extensions":        {"extensions", view{title: "Database Extensions", desc: "Manage what extensions are installed in your database", docs: docs + "extensions", load: all(sqlExtensions)}},
		"indexes":           {"indexes", view{title: "Database Indexes", desc: "Improve query performance against your database", docs: docs + "query-optimization", load: s.pick(list(sqlIndexes), s.liteIndexes)}},
		"publications":      {"publications", view{title: "Database Publications", load: all(sqlPublications)}},
		"publications/:oid": {"publication", view{title: "Database Publications", load: s.loadPublication}},
		"policies":          {"policies", view{title: "Policies", desc: "Manage Row Level Security policies for your tables", docs: docs + "postgres/row-level-security", load: s.loadPolicies}},
		"roles":             {"roles", view{title: "Database Roles", desc: "Manage access control to your database through users, groups, and permissions", docs: docs + "postgres/roles", load: s.loadRoles}},
		"migrations":        {"migrations", view{title: "Database Migrations", desc: "Track changes to your database over time", docs: "https://supabase.com/docs/guides/deployment/database-migrations", load: s.loadMigrations}},
		"settings":          {"settings", view{title: "Database Settings", desc: "Connections, security, and network configuration", width: "max-w-[768px]", load: s.pick(static(nil), s.liteSettings)}},
	}
	if s.lite != nil {
		screens = map[string]screen{"tables": screens["tables"], "tables/:oid": screens["tables/:oid"], "indexes": screens["indexes"], "policies": screens["policies"], "settings": screens["settings"]}
	}
	for path, v := range screens {
		p.GET("/database/"+path, func(c *gin.Context) {
			pg := &Page{Title: v.view.title, Section: "Database", Rail: "Database", Menu: s.databaseMenu(), Search: c.Query("search")}
			if err := s.schemas(c, pg); err != nil {
				s.fail(c, pg, err)
				return
			}
			d, err := v.view.load(c, pg)
			if errors.Is(err, errNotFound) {
				c.Status(http.StatusNotFound)
				s.render(c, "notfound", &Page{Title: "Page not found", Rail: "Database"})
				return
			} else if err != nil {
				s.fail(c, pg, err)
				return
			}
			if s.lite == nil && (v.name == "tables" || v.name == "policies") {
				t, err := s.one(c, `select not exists(select 1 from pg_event_trigger where evtname='ensure_rls') as show`)
				d["rlsnotice"] = err == nil && t["show"] == true
				if off, _ := c.Cookie("hide-rls"); off != "" {
					d["rlsnotice"] = false
				}
			}
			d["returns"], d["tables"] = distinct(d["rows"], "returns"), distinct(d["rows"], "table")
			for k, x := range (row{"title": v.view.title, "desc": v.view.desc, "docs": v.view.docs, "width": v.view.width, "view": v.name}) {
				if _, ok := d[k]; !ok {
					d[k] = x
				}
			}
			pg.Title, pg.Data = d["title"].(string), d
			s.render(c, "database", pg)
		})
	}
	p.GET("/database", func(c *gin.Context) { c.Redirect(http.StatusTemporaryRedirect, base+"/database/tables") })
	p.GET("/database/triggers", func(c *gin.Context) {
		c.Redirect(http.StatusTemporaryRedirect, base+"/database/triggers/data")
	})
	p.GET("/auth/policies", func(c *gin.Context) { c.Redirect(http.StatusTemporaryRedirect, base+"/database/policies") })
	s.formRoutes(p)
}

// distinct lists the values of a column, for a filter menu.
func distinct(rows any, key string) []string {
	var out []string
	r, _ := rows.([]row)
	for _, x := range r {
		if v, ok := x[key].(string); ok && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

// schemas fills the schema picker and chooses the current one.
func (s *Studio) schemas(c *gin.Context, p *Page) error {
	if s.lite != nil {
		p.Schemas, p.Schema = liteSchemas, "public"
		if q := c.Query("schema"); slices.Contains(liteSchemas, q) {
			p.Schema = q
		}
		return nil
	}
	r, err := s.rows(c, `select nspname as name from pg_namespace where nspname !~ '^pg_(toast|temp)' and nspname not in ('pg_catalog','information_schema') order by 1`)
	if err != nil {
		return err
	}
	want := c.DefaultQuery("schema", "public")
	for _, x := range r {
		n := x["name"].(string)
		p.Schemas = append(p.Schemas, n)
		if n == want {
			p.Schema = n
		}
	}
	if p.Schema == "" {
		p.Schema = "public"
	}
	return nil
}

// oid reads a numeric id from the query or the path; 0 means none.
func oid(v string) uint32 {
	n, _ := strconv.ParseUint(v, 10, 32)
	return uint32(n)
}

func (s *Studio) one(ctx context.Context, sql string, args ...any) (row, error) {
	r, err := s.rows(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, errNotFound
	}
	return r[0], nil
}

const sqlRelation = `select c.oid::int8 as oid, n.nspname as schema, c.relname as name, c.relkind::text as kind, c.relrowsecurity as rls,
 obj_description(c.oid,'pg_class') as comment from pg_class c join pg_namespace n on n.oid=c.relnamespace where c.oid=$1 and c.relkind in ('r','p','v','m','f')`

func (s *Studio) relation(c *gin.Context, id uint32) (row, error) {
	if s.lite != nil {
		return s.liteRelation(id)
	}
	return s.one(c, sqlRelation, id)
}

func (s *Studio) loadColumns(c *gin.Context, p *Page) (row, error) {
	t, err := s.relation(c, oid(c.Param("oid")))
	if err != nil {
		return nil, err
	}
	if s.lite != nil {
		return s.liteColumns(t)
	}
	r, err := s.rows(c, sqlColumns, t["oid"])
	return row{"title": t["name"], "desc": t["comment"], "table": t, "rows": r, "editable": t["kind"] == "r" || t["kind"] == "p"}, err
}

func (s *Studio) loadPublication(c *gin.Context, p *Page) (row, error) {
	pub, err := s.one(c, `select oid::int8 as oid, pubname as name, puballtables as all from pg_publication where oid=$1`, oid(c.Param("oid")))
	if err != nil {
		return nil, err
	}
	r, err := s.rows(c, `select c.oid::int8 as oid, n.nspname as schema, c.relname as name, coalesce(obj_description(c.oid,'pg_class'),'') as comment,
 exists(select 1 from pg_publication_tables t where t.pubname=$1 and t.schemaname=n.nspname and t.tablename=c.relname) as on
 from pg_class c join pg_namespace n on n.oid=c.relnamespace where c.relkind in ('r','p') and `+userSchemas+` order by 2,3`, pub["name"])
	return row{"pub": pub, "rows": r}, err
}

func (s *Studio) loadPolicies(c *gin.Context, p *Page) (row, error) {
	if s.lite != nil {
		return s.litePolicies(p.Schema), nil
	}
	r, err := s.rows(c, `select c.oid::int8 as oid, c.relname as name, c.relrowsecurity as rls,
 has_schema_privilege('anon', c.relnamespace, 'usage') and (has_any_column_privilege('anon',c.oid,'select') or has_any_column_privilege('authenticated',c.oid,'select')) as reachable
 from pg_class c where c.relkind in ('r','p') and c.relnamespace=$1::text::regnamespace order by 2`, ident(p.Schema))
	if err != nil {
		return nil, err
	}
	pol, err := s.rows(c, sqlPolicies+` where c.relnamespace=$1::text::regnamespace order by p.polname`, ident(p.Schema))
	if err != nil {
		return nil, err
	}
	exposed := s.exposed(p.Schema)
	for _, t := range r {
		var own []row
		for _, x := range pol {
			if x["table"] == t["oid"] {
				own = append(own, x)
			}
		}
		t["policies"], t["api"] = own, exposed && t["reachable"].(bool)
	}
	return row{"rows": r}, nil
}

// exposed tells whether the REST API serves a schema.
func (s *Studio) exposed(schema string) bool {
	for _, x := range s.cfg.Schemas {
		if x == schema {
			return true
		}
	}
	return false
}

var systemRoles = map[string]bool{"anon": true, "authenticated": true, "authenticator": true, "dashboard_user": true, "pgbouncer": true,
	"service_role": true, "supabase_admin": true, "supabase_auth_admin": true, "supabase_etl_admin": true, "supabase_functions_admin": true,
	"supabase_privileged_role": true, "supabase_read_only_user": true, "supabase_realtime_admin": true, "supabase_replication_admin": true, "supabase_storage_admin": true}

func (s *Studio) loadRoles(c *gin.Context, p *Page) (row, error) {
	r, err := s.rows(c, `select r.oid::int8 as oid, r.rolname as name, r.rolcanlogin as login, r.rolcreaterole as createrole, r.rolcreatedb as createdb,
 r.rolbypassrls as bypassrls, r.rolreplication as replication, r.rolsuper as super, (select count(*)::int from pg_stat_activity a where a.usesysid=r.oid) as connections
 from pg_roles r where r.rolname !~ '^pg_' order by 2`)
	if err != nil {
		return nil, err
	}
	for _, x := range r {
		x["system"] = systemRoles[x["name"].(string)]
		x["connections"] = int(x["connections"].(int32))
		var ps []row
		for _, v := range rolePrivileges {
			ps = append(ps, row{"label": v.label, "on": x[v.key]})
		}
		x["privileges"] = ps
	}
	n, err := s.one(c, `select (select count(*)::int from pg_stat_activity where backend_type='client backend') as used, current_setting('max_connections')::int as max`)
	if err != nil {
		return nil, err
	}
	n["rows"] = r
	return n, nil
}

var rolePrivileges = []struct{ key, label, on, off string }{
	{"login", "User can login", "LOGIN", "NOLOGIN"},
	{"createrole", "User can create roles", "CREATEROLE", "NOCREATEROLE"},
	{"createdb", "User can create databases", "CREATEDB", "NOCREATEDB"},
	{"bypassrls", "User bypasses every row level security policy", "BYPASSRLS", "NOBYPASSRLS"},
	{"replication", "User can initiate streaming replication and put the system in and out of backup mode", "REPLICATION", "NOREPLICATION"},
	{"super", "User is a Superuser", "", ""},
}

func (s *Studio) loadMigrations(c *gin.Context, p *Page) (row, error) {
	n, err := s.one(c, `select to_regclass('supabase_migrations.schema_migrations') is not null as ok`)
	if err != nil || n["ok"] == false {
		return row{}, err
	}
	r, err := s.rows(c, `select version, coalesce(name,'') as name from supabase_migrations.schema_migrations order by version desc`)
	return row{"rows": r}, err
}

const userSchemas = `n.nspname !~ '^pg_' and n.nspname not in ('information_schema','auth','storage','realtime','_realtime','vault','extensions','graphql','graphql_public','net','pgbouncer','supabase_functions','supabase_migrations','cron','pgsodium','_analytics')`

const (
	sqlTables = `select c.oid::int8 as oid, c.relname as name, c.relkind::text as kind,
 case c.relkind when 'v' then 'view' when 'm' then 'materialized view' when 'f' then 'foreign table' else 'table' end as kindname,
 obj_description(c.oid,'pg_class') as comment,
 (select count(*) from pg_attribute a where a.attrelid=c.oid and a.attnum>0 and not a.attisdropped) as columns,
 coalesce((select n_live_tup from pg_stat_all_tables t where t.relid=c.oid),0) as rows, pg_size_pretty(pg_total_relation_size(c.oid)) as size,
 exists(select 1 from pg_publication_tables t where t.pubname='supabase_realtime' and t.schemaname=n.nspname and t.tablename=c.relname) as realtime
 from pg_class c join pg_namespace n on n.oid=c.relnamespace where n.nspname=$1 and c.relkind in ('r','p','v','m','f') order by c.relname`

	sqlColumns = `select a.attnum::int as num, a.attname as name, col_description(a.attrelid,a.attnum) as comment, format_type(a.atttypid,a.atttypmod) as type,
 t.typname as format, not a.attnotnull as nullable, pg_get_expr(d.adbin,d.adrelid) as def, a.attidentity::text as identity, a.attgenerated::text as generated
 from pg_attribute a join pg_type t on t.oid=a.atttypid left join pg_attrdef d on d.adrelid=a.attrelid and d.adnum=a.attnum
 where a.attrelid=$1 and a.attnum>0 and not a.attisdropped order by a.attnum`

	sqlFunctions = `select p.oid::int8 as oid, p.proname as name, case p.prokind when 'p' then 'procedure' when 'a' then 'aggregate' when 'w' then 'window' else 'function' end as kind,
 pg_get_function_arguments(p.oid) as args, coalesce(pg_get_function_result(p.oid),'-') as returns, p.prosecdef as definer
 from pg_proc p join pg_namespace n on n.oid=p.pronamespace where n.nspname=$1 and not exists(select 1 from pg_depend d where d.objid=p.oid and d.deptype='e') order by 2`

	sqlTriggers = `select t.oid::int8 as oid, t.tgname as name, c.relname as table, c.oid::int8 as table_oid, p.proname as function, pn.nspname as function_schema,
 case when t.tgtype&2=2 then 'BEFORE' when t.tgtype&64=64 then 'INSTEAD OF' else 'AFTER' end as timing,
 array_remove(array[case when t.tgtype&4=4 then 'INSERT' end, case when t.tgtype&16=16 then 'UPDATE' end, case when t.tgtype&8=8 then 'DELETE' end, case when t.tgtype&32=32 then 'TRUNCATE' end],null)::text[] as events,
 case when t.tgtype&1=1 then 'ROW' else 'STATEMENT' end as orientation, t.tgenabled<>'D' as enabled
 from pg_trigger t join pg_class c on c.oid=t.tgrelid join pg_namespace n on n.oid=c.relnamespace join pg_proc p on p.oid=t.tgfoid join pg_namespace pn on pn.oid=p.pronamespace
 where n.nspname=$1 and not t.tgisinternal order by 2`

	sqlEventTriggers = `select e.evtname as name, e.evtevent as event, p.proname as function, r.rolname as owner, e.evtenabled<>'D' as enabled
 from pg_event_trigger e join pg_proc p on p.oid=e.evtfoid join pg_roles r on r.oid=e.evtowner order by 1`

	sqlTypes = `select t.oid::int8 as oid, n.nspname as schema, t.typname as name, obj_description(t.oid,'pg_type') as comment,
 array_agg(e.enumlabel::text order by e.enumsortorder) as values from pg_type t join pg_namespace n on n.oid=t.typnamespace join pg_enum e on e.enumtypid=t.oid
 where n.nspname=$1 group by t.oid,n.nspname,t.typname order by 3`

	sqlExtensions = `select e.name, e.default_version as version, e.installed_version as installed, coalesce(e.comment,'') as comment, n.nspname as schema,
 case when e.name in ('pg_graphql','pg_net','pg_cron','vector','wrappers','pgmq','pgaudit','pgtap','postgis','pgjwt','pg_stat_statements','uuid-ossp','http','plv8','rum','timescaledb','pgroonga','pg_partman','pg_repack','hypopg','index_advisor')
  then 'https://supabase.com/docs/guides/database/extensions' else 'https://www.postgresql.org/docs/current/'||case when e.name='plpgsql' then 'plpgsql' else 'contrib' end||'.html' end as link
 from pg_available_extensions e left join pg_extension x on x.extname=e.name left join pg_namespace n on n.oid=x.extnamespace order by e.installed_version is null, 1`

	sqlIndexes = `select i.indexrelid::int8 as oid, t.relname as table, x.relname as name, pg_get_indexdef(i.indexrelid) as def,
 array(select pg_get_indexdef(i.indexrelid,k,true) from generate_series(1,i.indnkeyatts) k) as columns
 from pg_index i join pg_class t on t.oid=i.indrelid join pg_class x on x.oid=i.indexrelid join pg_namespace n on n.oid=t.relnamespace where n.nspname=$1 order by 2,3`

	sqlPublications = `select p.oid::int8 as oid, p.pubname as name, p.pubinsert as insert, p.pubupdate as update, p.pubdelete as delete, p.pubtruncate as truncate, p.puballtables as all,
 (select count(*) from pg_publication_tables t where t.pubname=p.pubname)::int as tables from pg_publication p order by 2`

	sqlPolicies = `select p.oid::int8 as oid, p.polrelid::int8 as table, p.polname as name, p.polpermissive as permissive,
 case p.polcmd when 'r' then 'SELECT' when 'a' then 'INSERT' when 'w' then 'UPDATE' when 'd' then 'DELETE' else 'ALL' end as command,
 case when p.polroles='{0}' then array['public'] else array(select rolname::text from pg_roles where oid=any(p.polroles) order by 1) end as roles,
 coalesce(pg_get_expr(p.polqual,p.polrelid),'') as using, coalesce(pg_get_expr(p.polwithcheck,p.polrelid),'') as check
 from pg_policy p join pg_class c on c.oid=p.polrelid`
)
