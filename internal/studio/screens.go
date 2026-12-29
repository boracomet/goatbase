package studio

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
)

//go:embed data/lints.sql
var sqlLints string

//go:embed data/functions.json
var functionsJSON []byte

var functionTemplates = func() (t []struct{ Value, Name, Description, Content string }) {
	if err := json.Unmarshal(functionsJSON, &t); err != nil {
		panic(err)
	}
	return
}()

func (s *Studio) screenRoutes(p *gin.RouterGroup) {
	page := func(g *gin.RouterGroup, path, name, title, rail string, m func(*gin.Context) []MenuGroup, load func(*gin.Context, *Page) (row, error)) {
		g.GET(path, func(c *gin.Context) {
			pg := &Page{Title: title, Section: strings.TrimPrefix(rail, "Project "), Rail: rail}
			if m != nil {
				pg.Menu = m(c)
			}
			d, err := load(c, pg)
			if errors.Is(err, errNotFound) {
				c.Status(http.StatusNotFound)
				s.render(c, "notfound", &Page{Title: "Page not found", Rail: rail})
				return
			}
			if err != nil {
				s.fail(c, pg, err)
				return
			}
			d["view"] = name
			pg.Data = d
			s.render(c, "screens", pg)
		})
	}
	fixed := func(g ...MenuGroup) func(*gin.Context) []MenuGroup {
		return func(*gin.Context) []MenuGroup { return cloneMenu(g) }
	}
	page(p, "", "home", "Default Project", "Project Overview", nil, func(c *gin.Context, p *Page) (row, error) {
		return row{"url": s.cfg.PublicURL, "anon": s.cfg.AnonKey, "pub": s.cfg.PublishableKey}, nil
	})
	if s.lite == nil {
		adv := fixed(menu("Advisors", "Security Advisor", "/advisors/security", "Performance Advisor", "/advisors/performance", "Query Performance", "!/observability/query-performance"))
		page(p, "/advisors/security", "advisor", "Security Advisor", "Advisors", adv, s.loadAdvisor("SECURITY"))
		page(p, "/advisors/performance", "advisor", "Performance Advisor", "Advisors", adv, s.loadAdvisor("PERFORMANCE"))
		page(p, "/advisors/rules/security", "rules", "Advisor settings", "Advisors", adv, s.loadRules("SECURITY"))
		page(p, "/advisors/rules/performance", "rules", "Advisor settings", "Advisors", adv, s.loadRules("PERFORMANCE"))
		obs := fixed(menu("General", "Query Performance", "/observability/query-performance", "Database Connections", "/observability/database-connections"))
		page(p, "/observability", "observability", "Overview", "Observability", obs, s.loadObservability)
		page(p, "/observability/query-performance", "queries", "Query Performance", "Observability", obs, s.loadQueries)
		page(p, "/observability/database-connections", "connections", "Database Connections", "Observability", obs, s.loadConnections)
		page(p, "/integrations", "integrations", "Integrations", "Integrations", s.integrationMenu, s.loadIntegrations)
		page(p, "/integrations/:id/:tab", "integration", "Integrations", "Integrations", s.integrationMenu, s.loadIntegration)
	}
	config := []MenuGroup{menu("Configuration", "General", "/settings/general", "API Keys", "/settings/api-keys", "JWT Keys", "/settings/jwt")}
	if s.lite == nil {
		config = append(config, menu("Integrations", "Data API", "!/integrations/data_api/overview", "Vault", "!/integrations/vault/overview"))
	}
	set := fixed(config...)
	for path, x := range map[string][2]string{"/settings/general": {"general", "Project Settings"}, "/settings/api-keys": {"api-keys", "API Keys"}, "/settings/api-keys/legacy": {"api-keys-legacy", "API Keys"},
		"/settings/jwt": {"jwt", "JWT Keys"}, "/settings/jwt/legacy": {"jwt-legacy", "JWT Keys"}, "/settings/log-drains": {"log-drains", "Log Drains"}} {
		page(p, path, x[0], x[1], "Project Settings", set, func(*gin.Context, *Page) (row, error) {
			return row{"cfg": s.cfg, "alg": map[bool]string{true: "ES256", false: "HS256"}[s.cfg.JWTKeys != ""]}, nil
		})
	}
	page(p, "/database/schemas", "schemas", "Schema Visualizer", "Database", fixed(s.databaseMenu()...), s.loadVisualizer)
	for from, to := range map[string]string{"/query-performance": "/observability/query-performance", "/settings": "/settings/general", "/settings/api": "/integrations/data_api/overview", "/advisors": "/advisors/security",
		"/explorer": "/sql/new", "/integrations/:id": "", "/settings/dashboard": "../../account/me", "/settings/jwt/signing-keys": "/settings/jwt"} {
		p.GET(from, func(c *gin.Context) {
			t := base + to
			if to == "" {
				t = base + "/integrations/" + c.Param("id") + "/overview"
			} else if strings.HasPrefix(to, "..") {
				t = "/account/me"
			}
			c.Redirect(http.StatusTemporaryRedirect, t)
		})
	}
	p.GET("/_/panel/:name", s.panel)
	p.POST("/_/assistant", s.assistant)
}

// ---- advisors

type lint struct {
	Name, Title, Level, Description, Detail, Remediation, Entity, Kind string
	Categories                                                         []string
	Metadata                                                           map[string]any
}

// advice remembers what the advisors found last, for the dot in the menu.
type advice struct {
	sync.Mutex
	at     time.Time
	levels map[string]string // rule: level
}

// adviceLevel answers from memory and refreshes it in the background: the
// rules take too long to wait for on every page.
func (s *Studio) adviceLevel(c *gin.Context) string {
	a, off, level := &s.advice, lintsOff(c), ""
	a.Lock()
	defer a.Unlock()
	if time.Since(a.at) > time.Minute {
		a.at = time.Now()
		go func() {
			list, err := s.lintRows(context.Background())
			if err != nil {
				return
			}
			m := map[string]string{}
			for _, x := range list {
				m[text(x["name"])] = text(x["level"])
			}
			a.Lock()
			a.levels = m
			a.Unlock()
		}()
	}
	for n, l := range a.levels {
		if !off[n] && (l == "ERROR" || l == "WARN" && level == "") {
			level = l
		}
	}
	return level
}

func (s *Studio) lintRows(ctx context.Context) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `select set_config('search_path','',true), set_config('pgrst.db_schemas',$1,true)`, strings.Join(s.cfg.Schemas, ", ")); err != nil {
		return nil, err
	}
	r, err := tx.Query(ctx, sqlLints)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(r, pgx.RowToMap)
}

func (s *Studio) lints(c *gin.Context) ([]lint, error) {
	list, err := s.lintRows(c)
	if err != nil {
		return nil, err
	}
	off := lintsOff(c)
	var out []lint
	for _, x := range list {
		l := lint{Name: text(x["name"]), Title: text(x["title"]), Level: text(x["level"]), Description: text(x["description"]), Detail: text(x["detail"]), Remediation: text(x["remediation"]), Categories: strs(x["categories"])}
		l.Metadata, _ = x["metadata"].(map[string]any)
		if off[l.Name] {
			continue
		}
		if n, _ := l.Metadata["name"].(string); n != "" {
			l.Entity = n
			if sc, _ := l.Metadata["schema"].(string); sc != "" {
				l.Entity = sc + "." + n
			}
		} else if e, _ := l.Metadata["entity"].(string); e != "" {
			l.Entity = e
		}
		l.Kind, _ = l.Metadata["type"].(string)
		out = append(out, l)
	}
	return out, nil
}

func lintsOff(c *gin.Context) map[string]bool {
	v, _ := c.Cookie("lints-off")
	m := map[string]bool{}
	for _, x := range strings.Split(v, ".") {
		m[x] = x != ""
	}
	return m
}

func (s *Studio) lintRule(c *gin.Context) (result, error) {
	n, off := c.Query("name"), lintsOff(c)
	if _, ok := lintTitles[n]; !ok {
		return nil, errNotFound
	}
	off[n] = c.Query("off") == "1"
	var l []string
	for k, v := range off {
		if v {
			l = append(l, k)
		}
	}
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie("lints-off", strings.Join(l, "."), 365*24*3600, "/", "", false, true)
	return done("Rule updated"), nil
}

func (s *Studio) loadAdvisor(cat string) func(*gin.Context, *Page) (row, error) {
	return func(c *gin.Context, p *Page) (row, error) {
		all, err := s.lints(c)
		if err != nil {
			return nil, err
		}
		n, cur := map[string]int{}, c.DefaultQuery("level", "ERROR")
		var out []lint
		for _, l := range all {
			if slices.Contains(l.Categories, cat) {
				if n[l.Level]++; l.Level == cur {
					out = append(out, l)
				}
			}
		}
		return row{"rows": out, "n": n, "level": cur, "cat": strings.ToLower(cat), "tabs": [][4]string{
			{"ERROR", "Errors", plural(n["ERROR"], "error"), "text-destructive-600"}, {"WARN", "Warnings", plural(n["WARN"], "warning"), "text-warning"}, {"INFO", "Info", plural(n["INFO"], "suggestion"), "text-brand-500"}}}, nil
	}
}

var lintTitles = map[string][2]string{
	"unindexed_foreign_keys": {"Unindexed foreign keys", "PERFORMANCE"}, "auth_users_exposed": {"Exposed Auth Users", "SECURITY"}, "auth_rls_initplan": {"Auth RLS Initialization Plan", "PERFORMANCE"},
	"no_primary_key": {"No Primary Key", "PERFORMANCE"}, "unused_index": {"Unused Index", "PERFORMANCE"}, "multiple_permissive_policies": {"Multiple Permissive Policies", "PERFORMANCE"},
	"policy_exists_rls_disabled": {"Policy Exists RLS Disabled", "SECURITY"}, "rls_enabled_no_policy": {"RLS Enabled No Policy", "SECURITY"}, "duplicate_index": {"Duplicate Index", "PERFORMANCE"},
	"security_definer_view": {"Security Definer View", "SECURITY"}, "function_search_path_mutable": {"Function Search Path Mutable", "SECURITY"}, "rls_disabled_in_public": {"RLS Disabled in Public", "SECURITY"},
	"extension_in_public": {"Extension in Public", "SECURITY"}, "rls_references_user_metadata": {"RLS references user metadata", "SECURITY"}, "materialized_view_in_api": {"Materialized View in API", "SECURITY"},
	"foreign_table_in_api": {"Foreign Table in API", "SECURITY"}, "unsupported_reg_types": {"Unsupported reg types", "SECURITY"}, "insecure_queue_exposed_in_api": {"Insecure Queue Exposed in API", "SECURITY"},
	"table_bloat": {"Table Bloat", "PERFORMANCE"}, "fkey_to_auth_unique": {"Foreign Key to Auth Unique Constraint", "SECURITY"}, "extension_versions_outdated": {"Extension Versions Outdated", "SECURITY"},
	"sensitive_columns_exposed": {"Sensitive Columns Exposed", "SECURITY"}, "rls_policy_always_true": {"RLS Policy Always True", "SECURITY"}, "public_bucket_allows_listing": {"Public Bucket Allows Listing", "SECURITY"},
	"pg_graphql_anon_table_exposed": {"Public Can See Object in GraphQL Schema", "SECURITY"}, "pg_graphql_authenticated_table_exposed": {"Signed-In Users Can See Object in GraphQL Schema", "SECURITY"},
	"anon_security_definer_function_executable": {"Public Can Execute SECURITY DEFINER Function", "SECURITY"}, "authenticated_security_definer_function_executable": {"Signed-In Users Can Execute SECURITY DEFINER Function", "SECURITY"},
}

func (s *Studio) loadRules(cat string) func(*gin.Context, *Page) (row, error) {
	return func(c *gin.Context, p *Page) (row, error) {
		off := lintsOff(c)
		var r []row
		for k, v := range lintTitles {
			if v[1] == cat {
				r = append(r, row{"name": k, "title": v[0], "off": off[k]})
			}
		}
		slices.SortFunc(r, func(a, b row) int { return strings.Compare(a["title"].(string), b["title"].(string)) })
		return row{"rows": r, "cat": strings.ToLower(cat)}, nil
	}
}

// ---- observability

func (s *Studio) loadObservability(c *gin.Context, p *Page) (row, error) {
	r, err := s.one(c, `select (select count(*) from pg_stat_activity)::int as conns, current_setting('max_connections')::int as maxconns, pg_database_size(current_database()) as size,
 coalesce((select round(100*sum(heap_blks_hit)/nullif(sum(heap_blks_hit)+sum(heap_blks_read),0),2) from pg_statio_user_tables),100)::text as tablehit,
 coalesce((select round(100*sum(idx_blks_hit)/nullif(sum(idx_blks_hit)+sum(idx_blks_read),0),2) from pg_statio_user_indexes),100)::text as indexhit,
 version() as version, date_trunc('second', now()-pg_postmaster_start_time())::text as uptime`)
	if err != nil {
		return nil, err
	}
	slow := "–"
	if x, err := s.one(c, `select count(*)::text as n from extensions.pg_stat_statements where mean_exec_time > 1000`); err == nil {
		slow = x["n"].(string)
	}
	q := base + "/observability/query-performance"
	cards := []row{{"name": "Slow Queries", "value": slow, "href": q}, {"name": "Table Hit Rate", "value": r["tablehit"].(string) + "%", "href": q}, {"name": "Index Hit Rate", "value": r["indexhit"].(string) + "%", "href": q},
		{"name": "Connections", "value": fmt.Sprintf("%d / %d", r["conns"], r["maxconns"]), "href": base + "/observability/database-connections"},
		{"name": "Database Size", "value": size(r["size"].(int64)), "href": base + "/database/tables"}, {"name": "Database Uptime", "value": r["uptime"], "href": base + "/database/settings"}}
	health := []row{{"name": "Database", "ok": true}}
	for _, x := range []struct {
		n, path string
		h       http.Handler
	}{{"PostgREST", "/", s.svc.Rest}, {"Auth", "/health", s.svc.Auth}, {"Storage", "/status", s.svc.Storage}} {
		ctx, stop := context.WithTimeout(c, 5*time.Second)
		err := s.call(ctx, x.h, "GET", x.path, nil, nil)
		stop()
		h := row{"name": x.n, "ok": err == nil}
		if err != nil {
			h["error"] = err.Error()
		}
		health = append(health, h)
	}
	return row{"cards": cards, "health": health, "version": r["version"]}, nil
}

func (s *Studio) loadQueries(c *gin.Context, p *Page) (row, error) {
	order := map[string]string{"calls": "calls", "max": "max_exec_time", "mean": "mean_exec_time", "rows": "rows"}[c.Query("sort")]
	if order == "" {
		order = "total_exec_time"
	}
	r, err := s.rows(c, `select r.rolname::text as role, q.query, q.calls, round(q.total_exec_time::numeric,1)::float8 as total, round(q.max_exec_time::numeric,1)::float8 as max, round(q.mean_exec_time::numeric,1)::float8 as mean, round(q.min_exec_time::numeric,1)::float8 as min, q.rows,
 round((100*q.total_exec_time/nullif(sum(q.total_exec_time) over(),0))::numeric,1)::float8 as pct, coalesce(round((100.0*q.shared_blks_hit/nullif(q.shared_blks_hit+q.shared_blks_read,0))::numeric,1),100)::float8 as hit
 from extensions.pg_stat_statements q join pg_roles r on r.oid=q.userid order by q.`+order+` desc limit 100`)
	if err != nil {
		return row{"off": true}, nil
	}
	sum, err := s.one(c, `select count(*) filter (where mean_exec_time>1000)::text as slow, coalesce(round((100.0*sum(shared_blks_hit)/nullif(sum(shared_blks_hit)+sum(shared_blks_read),0))::numeric,2),100)::text as hit, coalesce(round((sum(rows)::numeric/nullif(sum(calls),0)),1),0)::text as avg from extensions.pg_stat_statements`)
	return row{"rows": r, "sum": sum, "roles": distinct(r, "role"), "sort": c.Query("sort")}, err
}

func (s *Studio) resetStatements(c *gin.Context) (result, error) {
	return done("The report was reset"), s.exec(c, "select extensions.pg_stat_statements_reset()")
}

func (s *Studio) loadConnections(c *gin.Context, p *Page) (row, error) {
	r, err := s.rows(c, `select pid, coalesce(usename::text,'') as role, coalesce(application_name,'') as app, coalesce(state,backend_type) as state, coalesce(left(query,2000),'') as query,
 coalesce(date_trunc('second',now()-query_start)::text,'') as age, coalesce(client_addr::text,'local') as addr, pid=pg_backend_pid() as me, array_to_string(pg_blocking_pids(pid),', ') as blocked
 from pg_stat_activity where backend_type='client backend' order by state<>'active', query_start desc nulls last`)
	return row{"rows": r, "roles": distinct(r, "role"), "states": distinct(r, "state")}, err
}

func (s *Studio) backendAction(c *gin.Context) (result, error) {
	fn, err := pick(c.Query("do"), "cancel", "terminate")
	if err != nil {
		return nil, err
	}
	r, err := s.one(c, `select pg_`+fn+`_backend($1) as ok`, int32(oid(c.Query("pid"))))
	if err == nil && r["ok"] != true {
		err = errors.New("The connection had ended already.")
	}
	return done("Done"), err
}

// ---- schema visualizer

func (s *Studio) loadVisualizer(c *gin.Context, p *Page) (row, error) {
	if err := s.schemas(c, p); err != nil {
		return nil, err
	}
	if s.lite != nil {
		return s.liteVisualizer(p.Schema), nil
	}
	t, err := s.rows(c, `select c.oid::int8 as id, c.relname::text as name, (select json_agg(json_build_object('n',a.attname,'t',t.typname,'pk',coalesce(a.attnum=any(pk.conkey),false),'nn',a.attnotnull,'u',exists(select 1 from pg_constraint u where u.conrelid=c.oid and u.contype='u' and u.conkey=array[a.attnum]),'id',a.attidentity<>'') order by a.attnum)
 from pg_attribute a join pg_type t on t.oid=a.atttypid where a.attrelid=c.oid and a.attnum>0 and not a.attisdropped) as cols
 from pg_class c join pg_namespace n on n.oid=c.relnamespace left join pg_constraint pk on pk.conrelid=c.oid and pk.contype='p' where n.nspname=$1 and c.relkind in ('r','p') order by c.relname`, p.Schema)
	if err != nil {
		return nil, err
	}
	l, err := s.rows(c, `select k.conrelid::int8 as a, k.confrelid::int8 as b, (select attname::text from pg_attribute where attrelid=k.conrelid and attnum=k.conkey[1]) as ac, (select attname::text from pg_attribute where attrelid=k.confrelid and attnum=k.confkey[1]) as bc
 from pg_constraint k join pg_namespace n on n.oid=k.connamespace where k.contype='f' and n.nspname=$1`, p.Schema)
	if err != nil {
		return nil, err
	}
	return row{"graph": row{"tables": t, "links": l}, "n": len(t)}, nil
}

// ---- panels at the right side: connect, help, advisor

func (s *Studio) panel(c *gin.Context) {
	if c.Param("name") == "advisor" && s.lite != nil {
		reply(c, nil, errNotFound)
		return
	}
	d := row{"name": c.Param("name"), "cfg": s.cfg, "ready": aiReady(s.cfg.OpenAIKey)}
	switch c.Param("name") {
	case "connect", "help", "assistant":
	case "advisor":
		l, err := s.lints(c)
		if err != nil {
			reply(c, nil, err)
			return
		}
		slices.SortStableFunc(l, func(a, b lint) int {
			rank := map[string]int{"ERROR": 0, "WARN": 1, "INFO": 2}
			return rank[a.Level] - rank[b.Level]
		})
		if len(l) > 100 {
			l = l[:100]
		}
		d["rows"] = l
	default:
		reply(c, nil, errNotFound)
		return
	}
	s.fragment(c, "panel", d)
}

func intOr(v string, d int) int {
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	return d
}
