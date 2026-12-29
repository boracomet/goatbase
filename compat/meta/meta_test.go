//go:build compat

package meta

import (
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
)

func gets(paths ...string) (out []call) {
	for _, p := range paths {
		out = append(out, call{method: "GET", path: p})
	}
	return out
}

func with(method, path string, bodies ...string) (out []call) {
	for _, b := range bodies {
		out = append(out, call{method: method, path: path, body: b})
	}
	return out
}

var collections = []string{"column-privileges", "columns", "extensions", "foreign-tables", "functions", "indexes",
	"materialized-views", "policies", "publications", "roles", "schemas", "table-privileges", "tables", "triggers", "types", "views"}

func TestReads(t *testing.T) {
	reset(t)
	const encoding = "node-postgres sets client_encoding itself"
	same(t, call{method: "GET", path: "/config", known: encoding}, call{method: "GET", path: "/config/", known: encoding},
		call{method: "PATCH", path: "/functions/", body: "{}", known: "an empty id is not a route here"})
	same(t, gets("/", "/health", "/config/version", "/config?limit=3&offset=2", "/nothing",
		"/generators/dart", "/generators", "/query", "/config/x", "/roles?include_default_roles=true",
		"/types?include_array_types=true&included_schemas=pm_test", "/types?include_system_schemas=true",
		"/functions?include_system_schemas=true&included_schemas=pg_catalog&limit=300",
		"/columns?include_system_schemas=true&included_schemas=pg_catalog&limit=200",
		"/tables?include_columns=false", "/views?include_columns=false", "/materialized-views?include_columns=true",
		"/materialized-views?include_columns=true&limit=1", "/foreign-tables?include_columns=false",
		"/tables?include_columns=maybe", "/tables?include_columns=1", "/tables?include_columns=")...)
	for _, c := range collections {
		p := "/" + c
		same(t, gets(p, p+"/", p+"?included_schemas=pm_test", p+"?included_schemas=pm_test,public", p+"?included_schemas=",
			p+"?excluded_schemas=pm_test", p+"?limit=2", p+"?limit=0", p+"?limit=2&offset=1", p+"?limit=1.0", p+"?limit=x",
			p+"?limit=", p+"?limit=1&limit=2", p+"?offset=-1", p+"?limit=-1", p+"?include_system_schemas=x",
			p+"?include_system_schemas=true&limit=5", p+"/0", p+"/999999999", p+"/99999999999", p+"/abc", p+"/1/2")...)
	}
	for _, c := range collections {
		if strings.HasSuffix(c, "privileges") || c == "types" {
			continue
		}
		a, err := ref.send(call{method: "GET", path: "/" + c + "?included_schemas=pm_test"})
		if err != nil {
			t.Fatal(err)
		}
		var rows []struct {
			ID   json.RawMessage `json:"id"`
			Name string          `json:"name"`
		}
		if err := json.Unmarshal([]byte(a.body), &rows); err != nil {
			t.Fatal(c, err)
		}
		if len(rows) > 60 {
			rows = rows[:60]
		}
		for _, r := range rows {
			id := strings.Trim(string(r.ID), `"`)
			if c == "extensions" {
				id = url.PathEscape(r.Name)
			}
			same(t, gets("/"+c+"/"+id)...)
			if c == "tables" {
				same(t, gets("/columns/"+id, "/columns/"+id+"?limit=1&offset=1", "/columns/"+id+".x")...)
			}
		}
	}
}

func TestGenerators(t *testing.T) {
	reset(t)
	for _, l := range []string{"typescript", "go", "swift", "python"} {
		p := "/generators/" + l
		same(t, gets(p, p+"/", p+"?included_schemas=pm_test", p+"?included_schemas=pm_test,%20public", p+"?included_schemas=nope",
			p+"?excluded_schemas=pm_test", p+"?included_schemas=auth,storage,realtime,vault,extensions", p+"?included_schemas=public",
			p+"?included_schemas=pm_test&detect_one_to_one_relationships=true&postgrest_version=14.1",
			p+"?access_control=public&included_schemas=pm_test", p+"?access_control=x&included_schemas=nope")...)
	}
	// Names and labels that need quoting, wrapping or sorting with care.
	if err := run(`create type pm_test."Zeta-é" as enum ('b "q"', 'it''s', 'back\slash', 'x');
create type pm_test."_under" as enum ('日日日日日日日日日日日日日日日日日日日日', '本本本本本本本本本本本本本本本本本本本本', '語語語語語語語語語語語語語語語語語語語語', '字字字字字字字字字字字字字字字字字字字字');
create type pm_test.nested as (z pm_test.comp, "Ünï" pm_test.mood[], "日本" int);
create table pm_test."été" ("é" int, "_a" int, a int, "A" int, "B" int, b int, "a_b" int, "ab" int, "a b" int, "a-b" int, "$x" int, "x$" int, "10" int, "9" int, "in" int, "class" text, "bt` + "`" + `x" int, "日本" pm_test."Zeta-é", z pm_test."_under"[], n pm_test.nested, r pm_test.parent, rs pm_test.parent[]);
create table pm_test."Ete" (id int);
create table pm_test.ete (id int);
create function pm_test."Fn-1"(p pm_test.nested, "Other Arg" pm_test."Zeta-é" default 'x') returns table (r pm_test.parent, "weird name" json) language sql as 'select null::pm_test.parent, null::json';
create function pm_test.computed_json(pm_test.pair) returns json language sql as 'select null::json';
create function pm_test.setof_text(pm_test.pair) returns setof text language sql as 'select null::text';
create function pm_test.overload_long(value_with_a_long_name int[]) returns setof int language sql as 'select 1';
create function pm_test.overload_long(value_with_a_long_name text[]) returns setof int language sql as 'select 1';
create function pm_test.void_trigger() returns event_trigger language plpgsql as 'begin end';
create view pm_test.ruled as select 1 as a;
create rule r as on update to pm_test.ruled do instead nothing;`); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"typescript", "go", "swift", "python"} {
		same(t, gets("/generators/"+l+"?included_schemas=pm_test", "/generators/"+l+"?included_schemas=public,pm_test&detect_one_to_one_relationships=true")...)
	}
	if err := run(`create schema pm_test`); err == nil {
		t.Fatal("the schema should exist")
	}
}

func TestQuery(t *testing.T) {
	reset(t)
	for _, q := range []string{
		"select 1 as a, 'x' as b, null as c", "select 1; select 2 as b", "select 1; create temp table x(a int)", "", " ", ";",
		"select 9007199254740991::int8 a, 9007199254740993::int8 b, -9007199254740993 c, 1.50::numeric d, 1e30::float8 e, 1e-7::float8 f, 'NaN'::float8 g, '-0'::float8 h, 1.1::float4 i, 'Infinity'::float4 j",
		"select true a, false b, now() - now() c, '2020-01-02'::date d, '2020-01-02 03:04:05.678'::timestamp e, '2020-01-02 03:04:05+02'::timestamptz f, '1 day 2 hours'::interval g",
		`select '{"b":1,"a":[1,2.50,1e400,"é</script>"],"2":0,"1":0,"b":3}'::json a, '{"b":1.0,"a":null}'::jsonb b, '1e2'::json c, '"x"'::json d, 'null'::jsonb e`,
		`select '\xdeadbeef'::bytea a, ''::bytea b, array['\x01'::bytea,null] c`,
		"select '(1,2)'::point a, '<(1,2),3>'::circle b, array['(1,2)'::point] c, '[1,5)'::int4range d, '{1,2}'::int2vector e, '1 2'::oidvector f",
		`select array[1,null,3] a, array['a','b,"c\ ', null, 'NULL', ''] b, array[[1,2],[3,4]] c, '[0:1]={1,2}'::int[] d, '{}'::text[] e, array[1.50,2]::numeric[] f, array[9007199254740993,1]::int8[] g, array[true,false,null] h`,
		`select array['{"a":1}'::json] a, array['{"a":1}'::jsonb, null] b, array['1 day'::interval, '-1:02:03.5', '1 year 2 mons', '0'] c, array['2020-01-01'::date] d, array[now()-now()+'2020-01-01'::timestamptz] e, array['a'::name] f, array['1.2.3.4'::inet] g, array['1'::money] h, array['(1,2)'::int4range] i, array['[1,2)'::numrange] j, array[1.5::float8, 'NaN'] k`,
		"select 1 a, 2 b, 3 a", `select 1 "10", 2 "9", 3 x, 4 "01", 5 "4294967295", 6 "-1"`, "select", "select 'pm_test.pair'::regclass a, 'x'::name b, '101'::bit(3) c, row(1,'a') d, 'pm_test.mood'::regtype e, 'sad'::pm_test.mood f, array['sad'::pm_test.mood] g",
		`select E'\u0001\t\n\u2028\u007f "\\ </a>&' as s, 'a'::"char" c, '<a/>'::xml x`,
		"select * from pm_test.pair", "insert into pm_test.pair values (1, 2)", "insert into pm_test.pair values (null, 2)",
		"select * from nope", "select\n  nope\nfrom pm_test.pair", "selec 1", "select 'é' ,\n 'ü', nope from pm_test.pair", "select 1/0",
		"select '日本語' x,\n\n '😀😀' y, z", "select \nfoo(", "do $$ begin raise exception 'boom' using hint = 'h', detail = 'd', errcode = 'P0123'; end $$",
		"do $$ begin perform 1/0; end $$", "do $$ begin execute 'selec 1'; end $$", "select pm_test.configured()", "select x'zz'", "'unclosed",
		"insert into pm_test.child values (77, 1)", "insert into pm_test.parent (j, arr, dmood, dom) values ('1', '{}', 'sad', -1)",
		"create table pm_test.positive (n int check (n > 0)); insert into pm_test.positive values (-1)", "begin; select 1 as x", "begin; selec", "rollback",
		"set role anon; select current_user", "select current_user", "set search_path = pm_test; select count(*) from pair", "show search_path",
		"create temp table keep(a int); select 1", "select * from keep", "prepare p as select 1; select 1", "execute p", "copy pm_test.pair to stdout",
		"explain (format json, costs off) select * from pm_test.pair where a = 1", "explain (costs off) select 1", "vacuum pm_test.pair", "select pg_sleep(0)",
		"notify x, 'y'", "listen x", "select 1 as \"?column?\", 2", "table pm_test.pair", "values (1, 'a'), (2, null)", "truncate pm_test.pair_ref",
		"select repeat('x', 100000) x, generate_series(1, 20) n",
	} {
		same(t, call{method: "POST", path: "/query", body: sqlBody(q)})
	}
	same(t, with("POST", "/query",
		`{"query":"select $1::int a, $2 b, $3::bool c, $4::text[] d, $5::jsonb e, $6::float8 f, $7 g","parameters":[1,"x",true,["a\"b","\\",null],{"b":1,"a":"é"},1.5,null]}`,
		`{"query":"select $1::int[] a, $2::jsonb b","parameters":[[1,null,2],[1,2]]}`, `{"query":"select $1::int[][] a","parameters":[[[1,2],[3,4]]]}`,
		`{"query":"select 1 a","parameters":[]}`, `{"query":"select 1 a","parameters":null}`, `{"query":"select 1 a","parameters":{"a":1}}`,
		`{"query":"select 1 a","parameters":"x"}`, `{"query":"select 1 a","parameters":0}`, `{"query":"select $1 a","parameters":[]}`, `{"query":"select $1 a, $2 b","parameters":["x"]}`,
		`{"query":"select 1; select 2","parameters":["x"]}`, `{"query":"select $1::int","parameters":["x"]}`, `{"query":"select 1/$1::int","parameters":[0]}`,
		`{"query":"select $1::text a","parameters":[1e21]}`, `{"query":"insert into pm_test.pair values ($1,$2)","parameters":[1,2]}`,
		`{}`, `null`, `[]`, `"x"`, `1`, `{"query":null}`, `{"query":5}`, `{"query":true}`, `{`, `{"query":}`, `{"query":"x"`, `[1,]`, `{"query":"select 1"} x`, `nope`, `{'a':1}`,
		`tru`, `trux`, `[1`, `[1,`, `[1 2]`, `{"a"`, `{"a" 1}`, `{"a":1,`, `{"a":1,}`, `"abc`, "\"a\nb\"", `"\q"`, `"\u12x4"`, `-`, `-x`, `01`, `1.`, `1.x`, `1e`, `1ex`, "[1,\n\"é\" 2]", `{"query":"select 1", "parameters": [1, 2, nope], "more": "something long"}`,
		`{"aaaaaaaaaaaaaa":1, "b":x}`, `x23456789012345678901234567890123456789012345`)...)
	for _, p := range []string{"?statementTimeoutSecs=10", "?statementTimeoutSecs=1", "?queryTimeoutSecs=1", "?queryTimeoutSecs=0", "?queryTimeoutSecs=x", "?statementTimeoutSecs=x"} {
		for _, q := range []string{"select 1 a", "select nope", "select 1,\n  é"} {
			same(t, call{method: "POST", path: "/query" + p, body: sqlBody(q)})
		}
	}
	same(t, call{method: "POST", path: "/query?queryTimeoutSecs=1", body: sqlBody("select pg_sleep(3)")},
		call{method: "POST", path: "/query?statementTimeoutSecs=1", body: sqlBody("select pg_sleep(3)")},
		call{method: "POST", path: "/query"}, call{method: "POST", path: "/query", ctype: "application/json"},
		call{method: "POST", path: "/query", body: "select 1", ctype: "text/plain"}, call{method: "POST", path: "/query", body: "<a/>", ctype: "application/xml"},
		call{method: "POST", path: "/query", body: "a=1", ctype: "application/x-www-form-urlencoded"},
		call{method: "POST", path: "/query", body: `{"query":"select 1"}`, ctype: "application/json; charset=utf-8"},
		call{method: "PUT", path: "/query", body: `{"query":"select 1"}`}, call{method: "POST", path: "/query/", body: `{"query":"select 1"}`},
		call{method: "POST", path: "/query/format", body: `{"query":""}`}, call{method: "POST", path: "/query/format", body: `{}`},
		call{method: "POST", path: "/query/parse", body: `{}`},
		call{method: "POST", path: "/query/format", body: `{"query":"select 1"}`, known: "501"},
		call{method: "POST", path: "/query/parse", body: `{"query":"select 1"}`, known: "501"},
		call{method: "POST", path: "/query/deparse", body: `{"ast":{"version":170004,"stmts":[]}}`, known: "501"})
}

// TestRefusals sends changes that must fail before they reach an object.
func TestRefusals(t *testing.T) {
	reset(t)
	bodies := []string{``, `{}`, `[]`, `null`, `"x"`, `5`, `{`, `{"name":null}`, `{"name":{}}`, `{"name":["a","b"]}`, `{"name":"x","schema":"nope_nope","table":"nope"}`, `{"name":""}`}
	for _, c := range []string{"columns", "extensions", "functions", "policies", "publications", "roles", "schemas", "tables", "triggers"} {
		id := "/999999999"
		if c == "columns" {
			id += ".1"
		}
		for _, b := range bodies {
			creates := strings.Contains(b, "nope_nope") && (c == "publications" || c == "roles" || c == "schemas") || c == "roles" && b == `{"name":null}`
			if !creates && !(c == "publications" && b != "" && strings.Contains(b, `name":`)) {
				same(t, call{method: "POST", path: "/" + c, body: b})
			}
			same(t, call{method: "PATCH", path: "/" + c + id, body: b})
		}
		same(t, call{method: "DELETE", path: "/" + c + id}, call{method: "DELETE", path: "/" + c + id + "?cascade=true"},
			call{method: "DELETE", path: "/" + c + id + "?cascade=x"}, call{method: "DELETE", path: "/" + c}, call{method: "PATCH", path: "/" + c, body: "{}"},
			call{method: "PUT", path: "/" + c + id, body: "{}"}, call{method: "DELETE", path: "/" + c + "/0"}, call{method: "DELETE", path: "/" + c + "/0.0"},
			call{method: "PATCH", path: "/" + c + "/abc", body: "{}"}, call{method: "DELETE", path: "/" + c + id, ctype: "application/json"})
	}
	same(t, with("PATCH", "/roles/999999999", `{"config":[{"op":"x","path":"a"}]}`, `{"config":[{"path":"a"}]}`, `{"config":{"a":1}}`,
		`{"config":[{"op":"add","path":"a","value":{}}]}`, `{"connection_limit":"x"}`, `{"connection_limit":"5"}`, `{"can_login":"yes"}`, `{"can_login":"true"}`)...)
	same(t, with("POST", "/roles", `{"name":"x","config":{"a":{}}}`, `{"name":"x","member_of":{}}`, `{"name":"x","member_of":[{}]}`)...)
	same(t, with("POST", "/publications", `{"name":"x","tables":[{}]}`, `{"name":"x","tables":{}}`, `{"name":"x","publish_insert":"x"}`)...)
	same(t, with("PATCH", "/tables/999999999", `{"replica_identity":"x"}`, `{"primary_keys":[{}]}`, `{"primary_keys":"a"}`, `{"rls_enabled":2}`)...)
	same(t, with("POST", "/columns", `{"name":"a","type":"int4","table_id":"x"}`, `{"name":"a","type":"int4","table_id":1.5}`, `{"name":"a","type":"int4","table_id":"999999999"}`,
		`{"name":"a","type":"int4","table_id":0}`, `{"name":"a","type":"int4","table_id":1,"identity_generation":"x"}`, `{"name":"a","type":"int4","table_id":1,"default_value_format":5}`)...)
	same(t, with("PATCH", "/columns/1.1", `{"check":{}}`, `{"check":null}`, `{"check":5}`)...)
	same(t, call{method: "PATCH", path: "/columns/999999999", body: "{}"}, call{method: "PATCH", path: "/columns/1.a", body: "{}"})
	for _, m := range []string{"POST", "DELETE"} {
		same(t, with(m, "/table-privileges", ``, `{}`, `null`, `[]`, `[{}]`, `[{"relation_id":"x","grantee":"anon","privilege_type":"ALL"}]`, `[{"relation_id":1,"grantee":"anon","privilege_type":"NO"}]`,
			`[{"relation_id":1,"grantee":"anon"}]`, `[{"relation_id":999999999,"grantee":"anon","privilege_type":"ALL"}]`)...)
		same(t, with(m, "/column-privileges", ``, `{}`, `[{}]`, `[{"column_id":"x","grantee":"anon","privilege_type":"ALL"}]`, `[{"column_id":"1.1","grantee":"anon","privilege_type":"DELETE"}]`,
			`[{"column_id":"999999999.1","grantee":"anon","privilege_type":"ALL"}]`)...)
	}
}

// TestChanges does not list tables or policies: upstream gives those lists no
// fixed order, so two copies of the same objects may come out differently.
func TestChanges(t *testing.T) {
	inTurn(t, []call{
		{method: "POST", path: "/schemas", body: `{"name":"pm_test"}`},
		// Tables and columns.
		{method: "POST", path: "/tables", body: `{"name":"New Table","schema":"pm_test","comment":"it's \\ new"}`, save: "t"},
		{method: "POST", path: "/tables", body: `{"name":"New Table","schema":"pm_test"}`},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"id","type":"int8","is_primary_key":true,"is_identity":true,"identity_generation":"ALWAYS","comment":"key"}`, save: "id"},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"Text Col","type":"text","default_value":"it's \\","is_nullable":false,"is_unique":true,"check":"length(\"Text Col\") > 1"}`, save: "c"},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"at","type":"timestamptz","default_value":"now()","default_value_format":"expression","is_nullable":true}`, save: "at"},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"arr","type":"int4[]","default_value":null}`},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"js","type":"jsonb","default_value":{"b":1,"a":[2]}}`},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"m","type":"pm_test.mood","default_value":"ok"}`},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"b","type":"bool","default_value":true}`},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"x","type":"int4","is_identity":true,"default_value":1}`},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"x","type":"nope"}`},
		{method: "POST", path: "/columns", body: `{"table_id":{{t}},"name":"b","type":"int4"}`},
		{method: "GET", path: "/columns/{{t}}"},
		{method: "PATCH", path: "/columns/{{c}}", body: `{"name":"renamed","type":"varchar","is_nullable":true,"is_unique":false,"comment":"c","drop_default":true,"check":null}`},
		{method: "PATCH", path: "/columns/{{c}}", body: `{"is_unique":true,"check":"renamed <> ''","default_value":5}`},
		{method: "PATCH", path: "/columns/{{c}}", body: `{"check":"b","comment":""}`},
		{method: "PATCH", path: "/columns/{{c}}", body: `{"check":"b or renamed = ''"}`},
		{method: "PATCH", path: "/columns/{{c}}", body: `{"check":"true"}`},
		{method: "PATCH", path: "/columns/{{c}}", body: `{"type":"int4"}`},
		{method: "PATCH", path: "/columns/{{c}}", body: `{"drop_default":true,"type":"int4"}`},
		{method: "PATCH", path: "/columns/{{c}}", body: `{"is_nullable":false,"is_identity":true}`},
		{method: "PATCH", path: "/columns/{{id}}", body: `{"identity_generation":"BY DEFAULT"}`},
		{method: "PATCH", path: "/columns/{{id}}", body: `{"is_identity":false}`},
		{method: "PATCH", path: "/columns/{{id}}", body: `{}`},
		{method: "PATCH", path: "/tables/{{t}}", body: `{"name":"renamed","rls_enabled":true,"rls_forced":true,"replica_identity":"FULL","comment":"new"}`},
		{method: "PATCH", path: "/tables/{{t}}", body: `{"primary_keys":[{"name":"b"},{"name":"id"}],"rls_enabled":false}`},
		{method: "PATCH", path: "/tables/{{t}}", body: `{"primary_keys":[{"name":"nope"}]}`},
		{method: "PATCH", path: "/tables/{{t}}", body: `{"primary_keys":[],"replica_identity":"INDEX","replica_identity_index":"nope"}`},
		{method: "PATCH", path: "/tables/{{t}}", body: `{"primary_keys":[],"replica_identity":"NOTHING","rls_forced":false}`},
		{method: "PATCH", path: "/tables/{{t}}", body: `{"schema":"nope_nope","name":"x"}`},
		{method: "PATCH", path: "/tables/{{t}}", body: `{}`},
		// Privileges.
		{method: "POST", path: "/table-privileges", body: `[{"relation_id":{{t}},"grantee":"anon","privilege_type":"SELECT","is_grantable":true},{"relation_id":{{t}},"grantee":"PUBLIC","privilege_type":"INSERT"}]`},
		{method: "POST", path: "/table-privileges", body: `[{"relation_id":{{t}},"grantee":"no \"such","privilege_type":"SELECT"}]`},
		{method: "DELETE", path: "/table-privileges", body: `[{"relation_id":{{t}},"grantee":"anon","privilege_type":"ALL"}]`},
		{method: "POST", path: "/column-privileges", body: `[{"column_id":"{{c}}","grantee":"anon","privilege_type":"SELECT","is_grantable":true},{"column_id":"{{id}}","grantee":"authenticated","privilege_type":"UPDATE"}]`},
		{method: "DELETE", path: "/column-privileges", body: `[{"column_id":"{{c}}","grantee":"anon","privilege_type":"SELECT"}]`},
		{method: "GET", path: "/column-privileges?included_schemas=pm_test"},
		// Functions, triggers and policies.
		{method: "POST", path: "/functions", body: `{"name":"f one","schema":"pm_test","args":["a int4","b int4"],"definition":"select a + b","return_type":"int4","behavior":"STABLE","security_definer":true,"config_params":{"search_path":"pm_test","work_mem":"'8MB'"}}`, save: "f"},
		{method: "POST", path: "/functions", body: `{"name":"f0","schema":"pm_test","args":["a int4","b int4 DEFAULT 2"],"definition":"select a + b","return_type":"int4"}`},
		{method: "POST", path: "/functions", body: `{"name":"f2","schema":"pm_test","definition":"begin return new; end","return_type":"trigger","language":"plpgsql"}`, save: "f2"},
		{method: "POST", path: "/functions", body: `{"name":"f3","schema":"pm_test","definition":"selec"}`},
		{method: "POST", path: "/functions", body: `{"schema":"pm_test"}`},
		{method: "PATCH", path: "/functions/{{f}}", body: `{"definition":"select a * b","name":"f_uno"}`},
		{method: "PATCH", path: "/functions/{{f}}", body: `{"definition":"select 'x'"}`},
		{method: "PATCH", path: "/functions/{{f}}", body: `{"schema":"nope_nope"}`},
		{method: "PATCH", path: "/functions/{{f}}", body: `{}`},
		{method: "POST", path: "/triggers", body: `{"name":"Trig 1","schema":"pm_test","table":"renamed","function_schema":"pm_test","function_name":"f2","function_args":["a'b","c"],"activation":"BEFORE","events":["UPDATE","INSERT"],"orientation":"ROW","condition":"new.b"}`, save: "tr"},
		{method: "POST", path: "/triggers", body: `{"name":"x","schema":"pm_test","table":"renamed","function_schema":"pm_test","function_name":"f2","activation":"BEFORE"}`},
		{method: "POST", path: "/triggers", body: `{"name":"x","schema":"pm_test","table":"renamed","function_schema":"pm_test","function_name":"nope","activation":"AFTER","events":["DELETE"]}`},
		{method: "PATCH", path: "/triggers/{{tr}}", body: `{"enabled_mode":"DISABLED","name":"trig"}`},
		{method: "PATCH", path: "/triggers/{{tr}}", body: `{"enabled_mode":"ALWAYS"}`},
		{method: "PATCH", path: "/triggers/{{tr}}", body: `{"enabled_mode":"REPLICA"}`},
		{method: "PATCH", path: "/triggers/{{tr}}", body: `{"enabled_mode":"ORIGIN"}`},
		{method: "DELETE", path: "/triggers/{{tr}}?cascade=true"},
		{method: "GET", path: "/triggers/{{tr}}"},
		{method: "POST", path: "/policies", body: `{"name":"Pol 1","schema":"pm_test","table":"renamed","definition":"id > 0","check":"b","action":"RESTRICTIVE","command":"UPDATE","roles":["anon","authenticated"]}`, save: "p"},
		{method: "POST", path: "/policies", body: `{"name":"p2","schema":"pm_test","table":"renamed"}`, save: "p2"},
		{method: "POST", path: "/policies", body: `{"name":"p2","schema":"pm_test","table":"renamed","roles":"anon"}`},
		{method: "POST", path: "/policies", body: `{"name":"p2","schema":"pm_test","table":"renamed"}`},
		{method: "PATCH", path: "/policies/{{p}}", body: `{"name":"pol","definition":"id > 1","check":"not b","roles":["public"]}`},
		{method: "PATCH", path: "/policies/{{p}}", body: `{"definition":"nope"}`},
		{method: "DELETE", path: "/policies/{{p}}"},
		{method: "GET", path: "/policies/{{p2}}"},
		// Extensions, in the test schema.
		{method: "GET", path: "/extensions/postgres_fdw"},
		{method: "DELETE", path: "/extensions/postgres_fdw"},
		{method: "DELETE", path: "/extensions/postgres_fdw?cascade=true"},
		{method: "POST", path: "/extensions", body: `{"name":"postgres_fdw","schema":"pm_test","version":"1.1","cascade":true}`},
		{method: "PATCH", path: "/extensions/postgres_fdw", body: `{"update":true}`},
		{method: "PATCH", path: "/extensions/postgres_fdw", body: `{"update":true,"version":"9"}`},
		{method: "PATCH", path: "/extensions/postgres_fdw", body: `{"schema":"nope_nope"}`},
		{method: "DELETE", path: "/extensions/postgres_fdw"},
		// Removal.
		{method: "DELETE", path: "/functions/{{f2}}"},
		{method: "DELETE", path: "/functions/{{f}}"},
		{method: "DELETE", path: "/columns/{{c}}?cascade=true"},
		{method: "DELETE", path: "/columns/{{at}}"},
		{method: "GET", path: "/columns/{{c}}"},
		{method: "GET", path: "/tables/{{t}}"},
		{method: "DELETE", path: "/tables/{{t}}"},
		{method: "GET", path: "/tables/{{t}}"},
	}...)
}

// TestCluster makes objects that do not belong to a schema.
func TestCluster(t *testing.T) {
	if os.Getenv("META_CLUSTER") == "" {
		t.Skip("META_CLUSTER is not set")
	}
	inTurn(t, []call{
		{method: "POST", path: "/schemas", body: `{"name":"PM two","owner":"postgres"}`, save: "s"},
		{method: "PATCH", path: "/schemas/{{s}}", body: `{"name":"pm_two","owner":"postgres"}`},
		{method: "PATCH", path: "/schemas/{{s}}", body: `{"owner":"nope"}`},
		{method: "PATCH", path: "/schemas/{{s}}", body: `{}`},
		{method: "POST", path: "/query", body: sqlBody("create table pm_two.t(a int)")},
		{method: "DELETE", path: "/schemas/{{s}}"},
		{method: "DELETE", path: "/schemas/{{s}}?cascade=true"},
		{method: "GET", path: "/schemas/{{s}}"},
		{method: "POST", path: "/schemas", body: `{"name":"pg_x"}`},

		{method: "POST", path: "/roles", body: `{"name":"pm_role","password":"s'x","can_login":true,"can_create_db":true,"connection_limit":7,"valid_until":"2030-01-01","member_of":["anon"],"config":{"search_path":"pm_test, public","statement_timeout":"5s","skip":""}}`, save: "r"},
		{method: "POST", path: "/roles", body: `{"name":"pm_role"}`},
		{method: "POST", path: "/roles", body: `{"name":"Pm Two","inherit_role":false,"admins":["pm_role"],"members":["authenticated"]}`, save: "r2"},
		{method: "POST", path: "/roles", body: `{"name":"pm_su","is_superuser":true}`},
		{method: "GET", path: "/roles/{{r}}"}, // the list has no fixed order
		{method: "PATCH", path: "/roles/{{r}}", body: `{"name":"pm_renamed","can_login":false,"can_create_role":true,"inherit_role":false,"connection_limit":-1,"config":[{"op":"remove","path":"statement_timeout"},{"op":"add","path":"work_mem","value":"8MB"},{"op":"replace","path":"search_path","value":"a,b"}]}`},
		{method: "PATCH", path: "/roles/{{r}}", body: `{"config":[{"op":"add","path":"","value":"8MB"}]}`},
		{method: "PATCH", path: "/roles/{{r}}", body: `{"config":[{"op":"add","path":"nope","value":"8MB"}]}`},
		{method: "PATCH", path: "/roles/{{r}}", body: `{"valid_until":"soon"}`},
		{method: "PATCH", path: "/roles/{{r}}", body: `{}`},
		{method: "DELETE", path: "/roles/{{r2}}"},
		{method: "DELETE", path: "/roles/{{r}}"},
		{method: "GET", path: "/roles/{{r}}"},

		{method: "POST", path: "/publications", body: `{"name":"pm pub","publish_insert":true,"publish_truncate":true,"tables":["pm_test.pair","pm_test.child"]}`, save: "p"},
		{method: "POST", path: "/publications", body: `{"name":"pm_all"}`, save: "all"},
		{method: "POST", path: "/publications", body: `{"name":"pm_none","tables":[],"publish_delete":true}`, save: "none"},
		{method: "POST", path: "/publications", body: `{"name":"pm_bad","tables":["nope"]}`},
		{method: "GET", path: "/publications"},
		{method: "GET", path: "/publications/{{p}}"},
		{method: "PATCH", path: "/publications/{{p}}", body: `{"name":"pm_pub","publish_update":true,"publish_insert":false,"tables":["pm_test.parent"]}`},
		{method: "PATCH", path: "/publications/{{p}}", body: `{"tables":[]}`},
		{method: "PATCH", path: "/publications/{{p}}", body: `{"owner":"nope"}`},
		{method: "PATCH", path: "/publications/{{p}}", body: `{"tables":null}`, save: "p"},
		{method: "PATCH", path: "/publications/{{p}}", body: `{"tables":["pm_test.pair"],"name":null}`, save: "p"},
		{method: "PATCH", path: "/publications/{{p}}", body: `{"publish_insert":"x"}`},
		{method: "PATCH", path: "/publications/1", body: `{"name":"x"}`},
		{method: "DELETE", path: "/publications/{{p}}"},
		{method: "DELETE", path: "/publications/{{all}}"},
		{method: "DELETE", path: "/publications/{{none}}"},
		{method: "GET", path: "/publications/{{none}}"},
	}...)
}
