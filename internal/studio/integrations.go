package studio

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

type integration struct {
	ID, Name, Desc, Icon, Img, Type, Source, Author, Docs string
	Beta                                                  bool
	Extensions                                            []string
	Tabs                                                  [][2]string // path, label
	Text                                                  []string
	Wrapper                                               *wrapper
}
type wrapper struct {
	Name, HandlerName, ValidatorName, Icon, Description, Label, DocsURL string
	Server                                                              struct{ Options []wrapperOption }
	Tables                                                              []wrapperTable
}
type wrapperOption struct {
	Name, Label                                                    string
	DefaultValue                                                   any
	Required, Encrypted, SecureEntry, Hidden, Editable, IsTextArea bool
	ReadOnly                                                       bool
	Type                                                           string
	Options                                                        []struct{ Label, Value string }
}
type wrapperTable struct {
	Label, Description string
	AvailableColumns   []struct{ Name, Type string }
	Options            []wrapperOption
}

func (o wrapperOption) def() string {
	if o.DefaultValue == nil {
		return ""
	}
	return fmt.Sprint(o.DefaultValue)
}

//go:embed data/wrappers.json
var wrappersJSON []byte

var integrations = func() []integration {
	list := []integration{
		{ID: "data_api", Name: "Data API", Desc: "Auto-generate an API directly from your database schema", Icon: "code-xml", Type: "Built in", Source: "Official", Author: "PostgREST compatible", Docs: guide + "data-api",
			Tabs: [][2]string{{"settings", "Settings"}, {"docs", "Docs"}}, Text: []string{"The Data API exposes REST endpoints for your project's database. The schemas and limits it uses are set through environment variables."}},
		{ID: "webhooks", Name: "Database Webhooks", Desc: "Send real-time data from your database to another system when a table event occurs", Icon: "webhook", Type: "Postgres Module", Source: "Official", Author: "Postgres extension", Docs: guide + "integrations", Extensions: []string{"pg_net"},
			Tabs: [][2]string{{"webhooks", "Webhooks"}}, Text: []string{"Database Webhooks allow you to send real-time data from your database to another system whenever a table event occurs via an HTTP request or an Edge Function. You can hook into three table events: INSERT, UPDATE, and DELETE. These are fired after the row change is committed."}},
		{ID: "vault", Name: "Vault", Desc: "Application level encryption for your project", Icon: "vault", Type: "Postgres Module", Source: "Official", Author: "Postgres extension", Beta: true, Docs: guide + "integrations", Extensions: []string{"supabase_vault"},
			Tabs: [][2]string{{"secrets", "Secrets"}}, Text: []string{"Vault is a Postgres extension that makes it safe and easy to store encrypted secrets and other data in your database.", "The secrets are stored on disk with authenticated encryption and are available in decrypted form through a Postgres view, so applications can use them from SQL."}},
		{ID: "cron", Name: "Cron", Desc: "Schedule recurring Jobs in Postgres", Icon: "clock-5", Type: "Postgres Module", Source: "Community", Author: "Citus Data", Docs: guide + "integrations", Extensions: []string{"pg_cron"},
			Tabs: [][2]string{{"jobs", "Jobs"}}, Text: []string{"Cron uses the pg_cron Postgres extension, which is a recurring job scheduler in Postgres. It uses the same syntax as a regular cron, but it allows you to schedule Postgres SQL commands directly from the database."}},
		{ID: "graphiql", Name: "GraphQL", Desc: "Run GraphQL queries through our interactive in-browser IDE", Icon: "braces", Type: "Postgres Module", Source: "Official", Author: "Postgres extension", Docs: guide + "integrations", Extensions: []string{"pg_graphql"},
			Tabs: [][2]string{{"graphiql", "GraphiQL"}}, Text: []string{"Write and run GraphQL queries against your database. The schema is built from your tables by the pg_graphql extension."}},
		{ID: "queues", Name: "Queues", Desc: "Lightweight message queue in Postgres", Icon: "layers", Type: "Postgres Module", Source: "Community", Author: "pgmq", Docs: guide + "integrations", Extensions: []string{"pgmq"},
			Tabs: [][2]string{{"queues", "Queues"}}, Text: []string{"Queues uses the pgmq Postgres extension, which is a durable Message Queue with guaranteed delivery in Postgres."}},
	}
	var w []wrapper
	if err := json.Unmarshal(wrappersJSON, &w); err != nil {
		panic(err)
	}
	for i := range w {
		x := &w[i]
		list = append(list, integration{ID: x.Name, Name: x.Label + " Wrapper", Desc: x.Description, Img: "/static" + x.Icon, Type: "Foreign Data Wrapper", Source: "Official", Author: "Postgres extension", Docs: x.DocsURL, Extensions: []string{"wrappers", "supabase_vault"},
			Tabs: [][2]string{{"wrappers", "Wrappers"}}, Text: []string{"This wrapper lets you query " + x.Label + " from Postgres as if it were a table. Credentials are kept in Vault."}, Wrapper: x})
	}
	slices.SortStableFunc(list, func(a, b integration) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return list
}()

func findIntegration(id string) *integration {
	for i := range integrations {
		if integrations[i].ID == id {
			return &integrations[i]
		}
	}
	return nil
}

func (s *Studio) installed(c *gin.Context) (ext, fdw map[string]bool, err error) {
	ext, fdw = map[string]bool{}, map[string]bool{}
	r, err := s.rows(c, `select extname::text as n, false as f from pg_extension union all select p.proname::text, true from pg_foreign_data_wrapper w join pg_proc p on p.oid=w.fdwhandler join pg_foreign_server v on v.srvfdw=w.oid`)
	for _, x := range r {
		if x["f"] == true {
			fdw[x["n"].(string)] = true
		} else {
			ext[x["n"].(string)] = true
		}
	}
	return
}

func (i *integration) on(ext, fdw map[string]bool) bool {
	for _, e := range i.Extensions {
		if !ext[e] {
			return false
		}
	}
	return i.Wrapper == nil || fdw[i.Wrapper.HandlerName]
}

func (s *Studio) integrationMenu(c *gin.Context) []MenuGroup {
	m := []MenuGroup{menu("", "Explore all", "/integrations")}
	m[0].Exact = true
	on := MenuGroup{}
	if ext, fdw, err := s.installed(c); err == nil {
		for i := range integrations {
			if x := &integrations[i]; x.on(ext, fdw) {
				on.Items = append(on.Items, MenuItem{Name: x.Name, Href: base + "/integrations/" + x.ID, Integration: x})
			}
		}
	}
	on.Title = fmt.Sprintf("Installed · %d", len(on.Items))
	return append(m, on)
}

func (s *Studio) loadIntegrations(c *gin.Context, p *Page) (row, error) {
	ext, fdw, err := s.installed(c)
	var r []row
	for i := range integrations {
		x := &integrations[i]
		r = append(r, row{"i": x, "on": x.on(ext, fdw)})
	}
	slices.SortStableFunc(r, func(a, b row) int {
		if a["on"] == b["on"] {
			return 0
		} else if a["on"] == true {
			return -1
		}
		return 1
	})
	var top []row
	for _, x := range [][2]string{{"cron", "cron"}, {"queues", "queues"}, {"stripe_wrapper", "stripe"}} {
		if i := findIntegration(x[0]); i != nil {
			dark := x[1] + "-cover.png"
			if x[1] == "cron" {
				dark = "cron-cover.webp"
			}
			top = append(top, row{"i": i, "on": i.on(ext, fdw), "dark": dark, "light": x[1] + "-cover-light.webp"})
		}
	}
	return row{"top": top, "rows": r}, err
}

func (s *Studio) loadIntegration(c *gin.Context, p *Page) (row, error) {
	i, tab := findIntegration(c.Param("id")), c.Param("tab")
	if i == nil || tab != "overview" && !slices.ContainsFunc(i.Tabs, func(t [2]string) bool { return t[0] == tab }) {
		return nil, errNotFound
	}
	p.Title = i.Name
	ext, fdw, err := s.installed(c)
	if err != nil {
		return nil, err
	}
	d := row{"i": i, "tab": tab, "on": i.on(ext, fdw), "ext": ext, "cfg": s.cfg}
	ready := true
	for _, e := range i.Extensions {
		ready = ready && ext[e]
	}
	d["ready"] = ready
	if !ready || tab == "overview" {
		return d, nil
	}
	switch tab {
	case "jobs":
		d["rows"], err = s.rows(c, `select j.jobid, coalesce(j.jobname::text,'') as name, j.schedule::text as schedule, j.command::text as command, j.active, r.status::text as status, r.return_message::text as msg, r.start_time as at
 from cron.job j left join lateral (select * from cron.job_run_details d where d.jobid=j.jobid order by d.runid desc limit 1) r on true order by j.jobid`)
		for _, x := range d["rows"].([]row) {
			x["last"] = stamp(x["at"])
		}
	case "queues":
		var q []row
		if q, err = s.rows(c, `select queue_name::text as name, is_unlogged as unlogged, is_partitioned as partitioned, created_at from pgmq.list_queues() order by 1`); err != nil {
			return nil, err
		}
		for _, x := range q {
			m, err := s.one(c, `select queue_length from pgmq.metrics($1)`, x["name"])
			if err != nil {
				return nil, err
			}
			x["n"], x["created"] = m["queue_length"], stamp(x["created_at"])
		}
		d["rows"] = q
		if n := c.Query("queue"); n != "" {
			if !slices.ContainsFunc(q, func(x row) bool { return x["name"] == n }) {
				return nil, errNotFound
			}
			d["queue"] = n
			d["messages"], err = s.rows(c, `select msg_id, read_ct, enqueued_at::text as at, vt > now() as hidden, vt::text as vt, message::text as body from `+ident("pgmq", "q_"+n)+` order by msg_id desc limit 100`)
		}
	case "secrets":
		d["rows"], err = s.rows(c, `select id::text as id, coalesce(name,'') as name, coalesce(description,'') as description, updated_at::text as updated from vault.secrets order by name nulls last`)
		if id := c.Query("reveal"); id != "" && err == nil {
			var r row
			if r, err = s.one(c, `select decrypted_secret as v from vault.decrypted_secrets where id::text=$1`, id); err == nil {
				d["reveal"], d["value"] = id, r["v"]
			}
		}
	case "webhooks":
		d["rows"], err = s.rows(c, sqlWebhooks+" order by 2")
		for _, x := range d["rows"].([]row) {
			x["args"] = hookArgs(x["raw"])
		}
	case "wrappers":
		d["rows"], err = s.rows(c, `select v.srvname::text as name, (select coalesce(array_agg(t.ftrelid::regclass::text order by 1),'{}') from pg_foreign_table t where t.ftserver=v.oid) as tables from pg_foreign_server v join pg_foreign_data_wrapper w on w.oid=v.srvfdw join pg_proc h on h.oid=w.fdwhandler
 where h.proname=$1 and ($1<>'wasm_fdw_handler' or w.fdwname=$2) order by 1`, i.Wrapper.HandlerName, i.Wrapper.Name)
	case "docs":
		d["rows"], err = s.rows(c, `select n.nspname::text as schema, c.relname::text as name, (select array_agg(attname::text order by attnum) from pg_attribute where attrelid=c.oid and attnum>0 and not attisdropped) as cols,
 (select array_agg(format_type(atttypid,atttypmod) order by attnum) from pg_attribute where attrelid=c.oid and attnum>0 and not attisdropped) as types
 from pg_class c join pg_namespace n on n.oid=c.relnamespace where n.nspname=any($1) and n.nspname<>'graphql_public' and c.relkind in ('r','p','v','m') order by 1,2`, s.cfg.Schemas)
		cur := c.Query("table")
		for _, x := range d["rows"].([]row) {
			x["full"] = x["schema"].(string) + "." + x["name"].(string)
			if cur == x["full"] || cur == "" {
				d["t"], cur = x, x["full"].(string)
			}
		}
	}
	return d, err
}

func (s *Studio) installExtension(c *gin.Context) (result, error) {
	i := findIntegration(c.Query("id"))
	if i == nil {
		return nil, errNotFound
	}
	q := "create schema if not exists extensions;"
	for _, e := range i.Extensions {
		in := " with schema extensions"
		switch e {
		case "pg_cron":
			in = " with schema pg_catalog"
		case "pgmq", "supabase_vault", "pg_graphql":
			in = ""
		}
		q += "create extension if not exists " + ident(e) + in + " cascade;"
		if e == "pg_cron" {
			q += "grant usage on schema cron to postgres; grant all privileges on all tables in schema cron to postgres;"
		}
	}
	return done("Successfully installed " + i.Name), s.exec(c, q)
}

// ---- cron

func (s *Studio) cronForm(c *gin.Context) (*Form, error) {
	r, f := row{"schedule": "*/5 * * * *", "active": true}, &Form{Title: "Create a new cron job", Submit: "Create cron job"}
	if id := oid(c.Query("id")); id != 0 {
		var err error
		if r, err = s.one(c, `select coalesce(jobname::text,'') as name, schedule::text as schedule, command::text as command, active from cron.job where jobid=$1`, int64(id)); err != nil {
			return nil, err
		}
		f.Title, f.Submit = "Edit "+text(r["name"]), "Save cron job"
	}
	f.Fields = []Field{{Name: "name", Label: "Name", Required: true, Value: text(r["name"]), ReadOnly: r["name"] != nil, Desc: "Cron jobs cannot be renamed once created"},
		{Name: "schedule", Label: "Schedule", Required: true, Value: text(r["schedule"]), Desc: "Cron syntax (minute, hour, day, month, weekday), or \"30 seconds\". The times are in GMT."}, separator,
		{Name: "command", Label: "SQL snippet", Type: "code", Wide: true, Rows: 8, Value: text(r["command"]), Placeholder: "select 1;"},
		{Name: "active", Label: "Active", Type: "switch", On: r["active"] == true}}
	return f, nil
}

func (s *Studio) saveCron(c *gin.Context) (result, error) {
	if strings.TrimSpace(c.PostForm("command")) == "" {
		return nil, errors.New("Write the SQL to run.")
	}
	q := fmt.Sprintf("select cron.schedule(%s, %s, %s);", literal(c.PostForm("name")), literal(c.PostForm("schedule")), literal(c.PostForm("command")))
	q += fmt.Sprintf("select cron.alter_job(job_id := (select jobid from cron.job where jobname=%s and username=current_user), active := %v)", literal(c.PostForm("name")), c.PostForm("active") != "")
	return done("Successfully saved cron job " + c.PostForm("name")), s.exec(c, q)
}

func (s *Studio) cronAction(c *gin.Context) (result, error) {
	id := oid(c.Query("id"))
	switch c.Query("do") {
	case "delete":
		return done("Successfully removed cron job"), s.exec(c, fmt.Sprintf("select cron.unschedule(%d::int8)", id))
	case "on", "off":
		return done("Cron job updated"), s.exec(c, fmt.Sprintf("select cron.alter_job(job_id := %d, active := %v)", id, c.Query("do") == "on"))
	}
	r, err := s.one(c, `select command from cron.job where jobid=$1`, int64(id))
	if err != nil {
		return nil, err
	}
	return done("The command of the cron job was run"), s.exec(c, r["command"].(string))
}

// ---- queues

var queueName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,46}$`)

func (s *Studio) queueForm(c *gin.Context) (*Form, error) {
	return &Form{Title: "Create a new queue", Submit: "Create queue", Fields: []Field{{Name: "name", Label: "Name", Required: true, Desc: "Lowercase letters, numbers and underscores"},
		{Name: "type", Label: "Type", Type: "select", Options: []Option{{Value: "basic", Label: "Basic queue"}, {Value: "unlogged", Label: "Unlogged queue (faster, lost after a crash)"}}},
		{Name: "rls", Label: "Enable Row Level Security (RLS)", Type: "switch", On: true, Desc: "Restrict access to your queue by enabling RLS and writing Postgres policies"}}}, nil
}

func (s *Studio) saveQueue(c *gin.Context) (result, error) {
	n := c.PostForm("name")
	if !queueName.MatchString(n) {
		return nil, errors.New("Use lowercase letters, numbers and underscores in the name.")
	}
	q := "select pgmq.create(" + literal(n) + ");"
	if c.PostForm("type") == "unlogged" {
		q = "select pgmq.create_unlogged(" + literal(n) + ");"
	}
	if c.PostForm("rls") != "" {
		q += "alter table " + ident("pgmq", "q_"+n) + " enable row level security;"
	}
	return done("Successfully created queue " + n), s.exec(c, q)
}

func (s *Studio) sendForm(c *gin.Context) (*Form, error) {
	return &Form{Title: "Add a message to the queue", Submit: "Add", Fields: []Field{{Name: "delay", Label: "Delay", Type: "number", Value: "0", Desc: "Seconds before the message can be read"},
		{Name: "body", Label: "Message payload", Type: "code", Wide: true, Rows: 10, Value: "{}", Desc: "The message in JSON format"}}}, nil
}

func (s *Studio) sendMessage(c *gin.Context) (result, error) {
	if !json.Valid([]byte(c.PostForm("body"))) {
		return nil, errors.New("The message is not valid JSON.")
	}
	d, _ := strconv.Atoi(c.PostForm("delay"))
	return done("Successfully added message to the queue"), s.exec(c, fmt.Sprintf("select pgmq.send(%s, %s::jsonb, %d)", literal(c.Query("name")), literal(c.PostForm("body")), d))
}

func (s *Studio) queueAction(c *gin.Context) (result, error) {
	n, id := literal(c.Query("name")), oid(c.Query("id"))
	to := result{"message": "Done", "redirect": base + "/integrations/queues/queues"}
	switch c.Query("do") {
	case "drop":
		return to, s.exec(c, "select pgmq.drop_queue("+n+")")
	case "purge":
		return done("Successfully purged the queue"), s.exec(c, "select pgmq.purge_queue("+n+")")
	case "delete", "archive":
		return done("Message removed"), s.exec(c, fmt.Sprintf("select pgmq.%s(%s, %d::int8)", c.Query("do"), n, id))
	}
	return nil, errors.New("unknown operation")
}

// ---- vault

func (s *Studio) secretForm(c *gin.Context) (*Form, error) {
	f, r := &Form{Title: "Add new secret", Submit: "Add secret", Dialog: true}, row{}
	if id := c.Query("id"); id != "" {
		var err error
		if r, err = s.one(c, `select coalesce(name,'') as name, coalesce(description,'') as d, decrypted_secret as v from vault.decrypted_secrets where id::text=$1`, id); err != nil {
			return nil, err
		}
		f.Title, f.Submit = "Edit secret", "Update secret"
	}
	f.Fields = []Field{{Name: "name", Label: "Name", Value: text(r["name"])}, {Name: "description", Label: "Description", Value: text(r["d"]), Placeholder: "Optional"},
		{Name: "secret", Label: "Secret value", Type: "code", Rows: 4, Value: text(r["v"])}}
	return f, nil
}

func (s *Studio) saveSecret(c *gin.Context) (result, error) {
	v, n, d := literal(c.PostForm("secret")), literal(c.PostForm("name")), literal(c.PostForm("description"))
	if c.PostForm("secret") == "" {
		return nil, errors.New("The secret has no value.")
	}
	if id := c.Query("id"); id != "" {
		return done("Successfully updated secret"), s.exec(c, "select vault.update_secret("+literal(id)+"::uuid, "+v+", "+n+", "+d+")")
	}
	return done("Successfully added new secret"), s.exec(c, "select vault.create_secret("+v+", nullif("+n+",''), "+d+")")
}

func (s *Studio) dropSecret(c *gin.Context) (result, error) {
	return done("Successfully deleted secret"), s.exec(c, "delete from vault.secrets where id="+literal(c.Query("id"))+"::uuid")
}

// ---- webhooks: triggers that run supabase_functions.http_request

const sqlWebhooks = `select t.oid::int8 as oid, t.tgname::text as name, n.nspname::text as schema, c.relname::text as table, c.oid::int8 as table_oid, t.tgargs as raw,
 array_remove(array[case when t.tgtype&4<>0 then 'INSERT' end, case when t.tgtype&16<>0 then 'UPDATE' end, case when t.tgtype&8<>0 then 'DELETE' end],null) as events
 from pg_trigger t join pg_class c on c.oid=t.tgrelid join pg_namespace n on n.oid=c.relnamespace join pg_proc p on p.oid=t.tgfoid
 where p.proname='http_request' and p.pronamespace=to_regnamespace('supabase_functions') and not t.tgisinternal`

func hookArgs(raw any) []string {
	b, _ := raw.([]byte)
	a := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	for len(a) < 5 {
		a = append(a, "")
	}
	return a
}

func (s *Studio) webhookForm(c *gin.Context) (*Form, error) {
	r, f := row{"events": []any{}}, &Form{Title: "Create a new database webhook", Submit: "Create webhook"}
	a := []string{"", "POST", `{"Content-Type":"application/json"}`, "{}", "5000"}
	if id := oid(c.Query("oid")); id != 0 {
		var err error
		if r, err = s.one(c, sqlWebhooks+" and t.oid=$1", id); err != nil {
			return nil, err
		}
		a, f.Title, f.Submit = hookArgs(r["raw"]), "Update webhook "+text(r["name"]), "Update webhook"
	}
	tables, err := s.rows(c, `select c.oid::text as v, n.nspname||'.'||c.relname as l from pg_class c join pg_namespace n on n.oid=c.relnamespace where c.relkind in ('r','p') and (`+userSchemas+` or n.nspname='auth') order by 2`)
	if err != nil {
		return nil, err
	}
	ev := options("INSERT", "UPDATE", "DELETE")
	for i := range ev {
		ev[i].On = slices.Contains(strs(r["events"]), ev[i].Value)
	}
	f.Fields = []Field{{Name: "name", Label: "Name of webhook", Required: true, Value: text(r["name"]), Desc: "Do not use spaces/whitespaces"}, separator,
		{Name: "table", Label: "Table", Type: "select", Options: column(tables), Value: fmt.Sprint(r["table_oid"]), Desc: "This is the table the trigger will watch for changes"},
		{Name: "events", Label: "Events", Type: "checks", Options: ev, Desc: "These are the events that are watched by the webhook, only the events selected above will fire the webhook"}, separator,
		{Name: "method", Label: "Method", Type: "select", Options: options("POST", "GET"), Value: a[1]},
		{Name: "url", Label: "URL", Type: "url", Required: true, Value: a[0], Placeholder: "http://api.com/path/resource", Desc: "URL of the HTTP request. Edge Functions are under /functions/v1/."},
		{Name: "timeout", Label: "Timeout", Type: "number", Value: a[4], Desc: "Between 1000 ms and 10,000 ms"},
		{Name: "headers", Label: "HTTP Headers", Type: "code", Rows: 3, Value: a[2], Desc: "A JSON object"}, {Name: "params", Label: "HTTP Parameters", Type: "code", Rows: 2, Value: a[3], Desc: "A JSON object"}}
	return f, nil
}

func (s *Studio) saveWebhook(c *gin.Context) (result, error) {
	ev := c.PostFormArray("events")
	if len(ev) == 0 {
		return nil, errors.New("Choose at least one event.")
	}
	for _, e := range ev {
		if _, err := pick(e, "INSERT", "UPDATE", "DELETE"); err != nil {
			return nil, err
		}
	}
	for _, k := range []string{"headers", "params"} {
		var m map[string]string
		if json.Unmarshal([]byte(c.PostForm(k)), &m) != nil {
			return nil, fmt.Errorf("The %s must be a JSON object with text values.", k)
		}
	}
	method, err := pick(c.PostForm("method"), "POST", "GET")
	if err != nil {
		return nil, err
	}
	ms := intOr(c.PostForm("timeout"), 0)
	if ms < 1000 || ms > 10000 {
		return nil, errors.New("The timeout must be between 1000 and 10000 ms.")
	}
	t, err := s.one(c, sqlRelation, oid(c.PostForm("table")))
	if err != nil {
		return nil, err
	}
	q := ""
	if id := oid(c.Query("oid")); id != 0 {
		o, err := s.one(c, sqlWebhooks+" and t.oid=$1", id)
		if err != nil {
			return nil, err
		}
		q = "drop trigger " + ident(o["name"].(string)) + " on " + ident(o["schema"].(string), o["table"].(string)) + ";"
	}
	q += fmt.Sprintf("create trigger %s after %s on %s for each row execute function supabase_functions.http_request(%s, %s, %s, %s, '%d')", ident(c.PostForm("name")), strings.Join(ev, " or "),
		ident(t["schema"].(string), t["name"].(string)), literal(c.PostForm("url")), literal(method), literal(c.PostForm("headers")), literal(c.PostForm("params")), ms)
	return done("Successfully saved webhook " + c.PostForm("name")), s.exec(c, q)
}

// ---- foreign data wrappers

func (s *Studio) wrapperFields(in []wrapperOption) (f []Field) {
	for _, o := range in {
		if o.Hidden {
			f = append(f, Field{Type: "hidden", Name: "o:" + o.Name, Value: o.def()})
			continue
		}
		x := Field{Name: "o:" + o.Name, Label: o.Label, Required: o.Required, Value: o.def()}
		if x.Label == "" {
			x.Label = o.Name
		}
		if o.SecureEntry {
			x.Type = "password"
		}
		if o.IsTextArea {
			x.Type, x.Rows = "code", 6
		}
		if len(o.Options) > 0 {
			x.Type = "select"
			for _, v := range o.Options {
				x.Options = append(x.Options, Option{Value: v.Value, Label: v.Label})
			}
		}
		f = append(f, x)
	}
	return
}

func (s *Studio) wrapperOf(c *gin.Context) (*wrapper, error) {
	if i := findIntegration(c.Query("id")); i != nil && i.Wrapper != nil {
		return i.Wrapper, nil
	}
	return nil, errNotFound
}

func (s *Studio) wrapperForm(c *gin.Context) (*Form, error) {
	w, err := s.wrapperOf(c)
	if err != nil {
		return nil, err
	}
	f := []Field{{Name: "name", Label: "Wrapper Name", Required: true, Value: w.Name[:strings.LastIndex(w.Name, "_")], Desc: "The server will be named after it, with the ending _server"}, separator}
	return &Form{Title: "Create a " + w.Label + " wrapper", Submit: "Save wrapper", Fields: append(f, s.wrapperFields(w.Server.Options)...)}, nil
}

func (s *Studio) saveWrapper(c *gin.Context) (result, error) {
	w, err := s.wrapperOf(c)
	if err != nil {
		return nil, err
	}
	n := strings.TrimSpace(c.PostForm("name"))
	if !queueName.MatchString(n) {
		return nil, errors.New("Use lowercase letters, numbers and underscores in the name.")
	}
	// The secrets go to Vault; the server only keeps their ids.
	b := fmt.Sprintf("do $goat$ declare o text[] := '{}'; k uuid; begin\nif not exists (select 1 from pg_foreign_data_wrapper where fdwname=%s) then create foreign data wrapper %s handler extensions.%s validator extensions.%s; end if;\n",
		literal(w.Name), ident(w.Name), ident(w.HandlerName), ident(w.ValidatorName))
	for _, o := range w.Server.Options {
		v := c.PostForm("o:" + o.Name)
		if v == "" {
			if o.Required {
				return nil, fmt.Errorf("%s is required.", o.Label)
			}
			continue
		}
		if o.Encrypted {
			b += fmt.Sprintf("k := vault.create_secret(%s, %s); o := o || format('%%I %%L', %s, k);\n", quoteIn(v), quoteIn(n+"_"+o.Name), literal(o.Name))
		} else {
			b += fmt.Sprintf("o := o || format('%%I %%L', %s, %s);\n", literal(o.Name), quoteIn(v))
		}
	}
	b += fmt.Sprintf("execute format('create server %%I foreign data wrapper %%I options (%%s)', %s, %s, array_to_string(o, ', ')); end $goat$", literal(n+"_server"), literal(w.Name))
	return done("Successfully created " + w.Label + " foreign data wrapper"), s.exec(c, b)
}

// quoteIn is literal for text inside the $goat$ block.
func quoteIn(v string) string { return literal(strings.ReplaceAll(v, "$goat$", "$goat $")) }

func (s *Studio) wrapperTableForm(c *gin.Context) (*Form, error) {
	w, err := s.wrapperOf(c)
	if err != nil {
		return nil, err
	}
	i, err := strconv.Atoi(c.Query("t"))
	if err != nil || i < 0 || i >= len(w.Tables) {
		return nil, errNotFound
	}
	t := w.Tables[i]
	var cols []string
	for _, k := range t.AvailableColumns {
		cols = append(cols, k.Name+" "+k.Type)
	}
	f := []Field{{Name: "schema", Label: "Schema", Required: true, Value: "public"}, {Name: "table", Label: "Table name", Required: true, Value: strings.ReplaceAll(strings.ToLower(t.Label), " ", "_")},
		{Name: "columns", Label: "Columns", Type: "code", Rows: 6, Value: strings.Join(cols, "\n"), Desc: "One column in a line: name and type"}, separator}
	return &Form{Title: "Add foreign table: " + t.Label, Submit: "Save table", Fields: append(f, s.wrapperFields(t.Options)...)}, nil
}

func (s *Studio) saveWrapperTable(c *gin.Context) (result, error) {
	w, err := s.wrapperOf(c)
	if err != nil {
		return nil, err
	}
	i, err := strconv.Atoi(c.Query("t"))
	if err != nil || i < 0 || i >= len(w.Tables) {
		return nil, errNotFound
	}
	var cols, opts []string
	for _, l := range strings.Split(c.PostForm("columns"), "\n") {
		if n, t, ok := strings.Cut(strings.TrimSpace(l), " "); ok {
			if t = strings.TrimSpace(t); !typeName.MatchString(t) && !typeName.MatchString(strings.TrimSuffix(t, "[]")) {
				return nil, fmt.Errorf("%q is not a type.", t)
			}
			cols = append(cols, ident(n)+" "+t)
		}
	}
	for _, o := range w.Tables[i].Options {
		if v := c.PostForm("o:" + o.Name); v != "" {
			opts = append(opts, ident(o.Name)+" "+literal(v))
		}
	}
	q := "create foreign table " + ident(c.PostForm("schema"), c.PostForm("table")) + " (" + strings.Join(cols, ", ") + ") server " + ident(c.Query("server"))
	if opts != nil {
		q += " options (" + strings.Join(opts, ", ") + ")"
	}
	return done("Foreign table created"), s.exec(c, q)
}

func (s *Studio) dropWrapper(c *gin.Context) (result, error) {
	n := c.Query("server")
	if findIntegration(c.Query("id")) == nil {
		return nil, errNotFound
	}
	q := "drop server " + ident(n) + " cascade;delete from vault.secrets where name like " + literal(strings.ReplaceAll(strings.TrimSuffix(n, "_server"), "_", `\_`)+`\_%`) +
		" and exists(select 1 from pg_extension where extname='wrappers')"
	return done("Successfully disabled the foreign data wrapper"), s.exec(c, q)
}
