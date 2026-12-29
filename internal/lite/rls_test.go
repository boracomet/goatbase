package lite

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

const rlsSchema = `
create table teams (id integer primary key, name text not null);
create table members (team_id integer references teams (id), user_id uuid, role text default 'reader', primary key (team_id, user_id));
create table notes (id integer primary key, owner uuid not null default auth.uid(), team_id integer references teams (id), title text unique, secret text, rank int);
create table comments (id integer primary key, note_id integer references notes (id) on delete cascade, text text);
create table tags (id integer primary key, label text);
create table note_tags (note_id integer references notes (id), tag_id integer references tags (id), primary key (note_id, tag_id));
alter table teams enable row level security;
alter table members enable row level security;
alter table notes enable row level security;
alter table comments enable row level security;
alter table tags enable row level security;
alter table note_tags enable row level security;
create policy "own membership" on members for select to authenticated using (user_id = (select auth.uid()));
create policy "my teams" on teams for select to authenticated using (id in (select team_id from members));
create policy "own or team" on notes for select to authenticated using (owner = auth.uid() or team_id in (select team_id from members));
create policy "write own" on notes for insert to authenticated with check (owner = auth.uid());
create policy "change own" on notes for update to authenticated using (owner = auth.uid());
create policy "delete own" on notes for delete to authenticated using (owner = auth.uid());
create policy "with note" on comments for select to authenticated using (exists (select 1 from notes n where n.id = comments.note_id));
create policy "tags" on tags for select using (true);
create policy "links" on note_tags for select to authenticated using (note_id in (select id from notes));
insert into teams values (1, 'red'), (2, 'blue');
insert into members values (1, '` + annID + `', 'admin'), (2, '` + bobID + `', 'admin');
insert into notes values
 (1, '` + annID + `', null, 'ann private', 's1', 30), (2, '` + annID + `', 1, 'ann red', 's2', 20),
 (3, '` + bobID + `', null, 'bob private', 's3', 10), (4, '` + bobID + `', 2, 'bob blue', 's4', 40), (5, '` + bobID + `', 1, 'bob to red', 's5', 5);
insert into comments values (1, 1, 'on 1'), (2, 3, 'on 3'), (3, 4, 'on 4'), (4, 5, 'on 5');
insert into tags values (1, 'x'), (2, 'y');
insert into note_tags values (1, 1), (3, 1), (4, 2), (5, 2);
`

// Ann sees the notes 1, 2 and 5, and nothing may tell her more about 3 and 4.
func TestRLSReading(t *testing.T) {
	f := start(t)
	f.exec(rlsSchema)
	ann := testUsers(f.svc, secret)["ann"]
	for q, want := range map[string]string{
		"notes?select=id&order=id":                                     `[{"id":1},{"id":2},{"id":5}]`,
		"notes?select=id&id=in.(3,4)":                                  `[]`,
		"notes?select=id&owner=eq." + bobID:                            `[{"id":5}]`,
		"notes?select=id&or=(id.eq.3,id.eq.1)":                         `[{"id":1}]`,
		"notes?select=id&not.and=(id.eq.1,id.eq.2)&order=id":           `[{"id":1},{"id":2},{"id":5}]`,
		"notes?select=id&secret=not.is.null&order=id":                  `[{"id":1},{"id":2},{"id":5}]`,
		"notes?select=id&secret=like.s*&order=rank":                    `[{"id":5},{"id":2},{"id":1}]`,
		"notes?select=id&order=secret.desc&limit=1":                    `[{"id":5}]`,
		"notes?select=id&offset=3":                                     `[]`,
		"notes?select=count":                                           `[{"count":3}]`,
		"teams?select=name,notes(id)&notes.order=id":                   `[{"name":"red","notes":[{"id":2},{"id":5}]}]`,
		"teams?select=name&id=eq.2":                                    `[]`,
		"comments?select=id,notes(title)&order=id":                     `[{"id":1,"notes":{"title":"ann private"}},{"id":4,"notes":{"title":"bob to red"}}]`,
		"comments?select=id,notes!inner(id)&notes.id=eq.3":             `[]`,
		"comments?select=id&order=notes(secret)":                       "",
		"tags?select=label,notes(id)&order=id&notes.order=id":          `[{"label":"x","notes":[{"id":1}]},{"label":"y","notes":[{"id":5}]}]`,
		"tags?select=label,notes!inner(id)&notes.secret=eq.s3":         `[]`,
		"tags?select=label,notes(count)&order=id":                      `[{"label":"x","notes":[{"count":1}]},{"label":"y","notes":[{"count":1}]}]`,
		"members?select=user_id":                                       `[{"user_id":"` + annID + `"}]`,
		"teams?select=members(user_id),name":                           `[{"members":[{"user_id":"` + annID + `"}],"name":"red"}]`,
		"notes?select=id,teams(name,members(role))&id=eq.5":            `[{"id":5,"teams":{"name":"red","members":[{"role":"admin"}]}}]`,
		"notes?select=id,comments(notes(comments(notes(id))))&id=eq.5": `[{"id":5,"comments":[{"notes":{"comments":[{"notes":{"id":5}}]}}]}]`,
		"notes?select=id&comments=not.is.null&order=id":                "",
		"notes?select=id,comments()&comments=not.is.null&order=id":     `[{"id":1},{"id":5}]`,
	} {
		r := f.do("GET", "/rest/v1/"+q, ann, nil)
		if want == "" {
			if r.code < 400 {
				t.Errorf("%s: %d %s", q, r.code, r.body)
			}
			continue
		}
		f.want(q, r, 200, want)
	}
	for _, h := range []string{"exact", "planned", "estimated"} {
		if r := f.do("HEAD", "/rest/v1/notes", ann, nil, "Prefer", "count="+h); r.header.Get("Content-Range") != "0-2/3" {
			t.Errorf("count=%s: %s", h, r.header.Get("Content-Range"))
		}
		if r := f.do("GET", "/rest/v1/notes?id=eq.3", ann, nil, "Prefer", "count="+h); r.header.Get("Content-Range") != "*/0" {
			t.Errorf("count=%s of a hidden row: %s", h, r.header.Get("Content-Range"))
		}
	}
	// A cast that fails on a hidden row would show its value.
	f.exec(`update notes set secret = '7' where id in (1, 2, 5)`)
	f.want("cast", f.do("GET", "/rest/v1/notes?select=n:secret::int&order=id", ann, nil), 200, `[{"n":7},{"n":7},{"n":7}]`)
	f.want("anon", f.do("GET", "/rest/v1/notes", "", nil), 200, `[]`)
}

func TestRLSWriting(t *testing.T) {
	f := start(t)
	f.exec(rlsSchema)
	who := testUsers(f.svc, secret)
	ann, rep, merge := who["ann"], "return=representation", "resolution=merge-duplicates"
	rows := func() string { return f.do("GET", "/rest/v1/notes?order=id", f.svc, nil).body }
	before := rows()
	for _, c := range []struct {
		what, method, path, body, prefer string
		code                             int
		want                             string // code of the error, or the body
	}{
		{"insert for bob", "POST", "notes", `{"id":9,"owner":"` + bobID + `"}`, "", 403, "42501"},
		{"one of two for bob", "POST", "notes", `[{"id":9,"owner":"` + annID + `"},{"id":10,"owner":"` + bobID + `"}]`, "", 403, "42501"},
		{"insert as anon", "POST", "notes", `{"id":9,"owner":"` + annID + `"}`, "anon", 401, "42501"},
		{"hidden key", "POST", "notes", `{"id":3,"owner":"` + bobID + `"}`, "", 403, "42501"},
		{"update hidden", "PATCH", "notes?id=eq.3", `{"title":"x"}`, rep, 200, `[]`},
		{"update visible, not mine", "PATCH", "notes?id=eq.5", `{"title":"x"}`, rep, 200, `[]`},
		{"update all but one", "PATCH", "notes?id=gt.2", `{"title":"x"}`, rep, 200, `[]`},
		{"give away", "PATCH", "notes?id=eq.1", `{"owner":"` + bobID + `"}`, "", 403, "42501"},
		{"give away, in a set", "PATCH", "notes?id=in.(1,2)", `{"owner":"` + bobID + `"}`, "", 403, "42501"},
		{"upsert hidden", "POST", "notes", `{"id":3,"title":"mine"}`, merge, 403, "42501"},
		{"upsert visible, not mine", "POST", "notes", `{"id":5,"title":"mine"}`, merge, 403, "42501"},
		{"upsert by another key", "POST", "notes?on_conflict=title", `{"title":"bob private","rank":1}`, merge, 403, "42501"},
		{"upsert to bob", "POST", "notes", `{"id":1,"owner":"` + bobID + `"}`, merge, 403, "42501"},
		{"ignored duplicate", "POST", "notes", `{"id":3,"title":"mine"}`, rep + ",resolution=ignore-duplicates", 201, `[]`},
		{"put hidden", "PUT", "notes?id=eq.3", `{"id":3,"owner":"` + annID + `","team_id":null,"title":"t","secret":"","rank":1}`, "", 403, "42501"},
		{"delete hidden", "DELETE", "notes?id=eq.3", "", rep, 200, `[]`},
		{"delete visible, not mine", "DELETE", "notes?id=eq.5", "", rep, 200, `[]`},
		{"no insert policy", "POST", "tags", `{"id":9}`, "", 403, "42501"},
		{"no update policy", "PATCH", "tags?id=eq.1", `{"label":"z"}`, rep, 200, `[]`},
		{"join a team", "POST", "members", `{"team_id":2,"user_id":"` + annID + `"}`, "", 403, "42501"},
	} {
		tok := ann
		if c.prefer == "anon" {
			tok, c.prefer = "", ""
		}
		r := f.do(c.method, "/rest/v1/"+c.path, tok, c.body, "Prefer", c.prefer)
		if strings.HasPrefix(c.want, "[") {
			f.want(c.what, r, c.code, c.want)
		} else {
			f.fails(c.what, r, c.code, c.want)
		}
		for _, leak := range []string{"bob", "s3", "s4"} {
			if strings.Contains(r.body, leak) {
				t.Errorf("%s: the answer shows %q: %s", c.what, leak, r.body)
			}
		}
		if now := rows(); now != before {
			t.Fatalf("%s changed the table:\n%s\n%s", c.what, before, now)
		}
	}
	f.want("own insert", f.do("POST", "/rest/v1/notes?select=id,owner", ann, `{"id":20}`, "Prefer", rep), 201, `[{"id":20,"owner":"`+annID+`"}]`)
	f.want("own upsert", f.do("POST", "/rest/v1/notes?select=id,rank", ann, `{"id":20,"rank":2}`, "Prefer", rep+","+merge), 200, `[{"id":20,"rank":2}]`)
	f.want("own update", f.do("PATCH", "/rest/v1/notes?rank=eq.2&select=id", ann, `{"rank":3}`, "Prefer", rep), 200, `[{"id":20}]`)
	f.want("own delete", f.do("DELETE", "/rest/v1/notes?id=gte.3&select=id", ann, nil, "Prefer", rep), 200, `[{"id":20}]`)
	f.want("service role", f.do("DELETE", "/rest/v1/notes?id=eq.2&select=id", f.svc, nil, "Prefer", rep), 200, `[{"id":2}]`)
	r := f.do("DELETE", "/rest/v1/notes?id=eq.5", f.svc, nil)
	f.fails("still tagged", r, 409, "23503")
	if !strings.Contains(r.str("message"), "note_tags_note_id_fkey") {
		t.Errorf("the wrong key is blamed: %s", r.body)
	}
}

// Permissive policies are joined with OR, restrictive ones with AND, each only
// for its commands and roles.
func TestRLSPolicies(t *testing.T) {
	f := start(t)
	ann := testUsers(f.svc, secret)["ann"]
	f.exec(`create table t (id integer primary key, a int, b text); insert into t values (1, 1, 'x'), (2, 2, 'y'), (3, null, 'z')`)
	ids := func(tok string) string {
		r := f.do("GET", "/rest/v1/t?select=id&order=id", tok, nil)
		if r.code != 200 {
			return r.str("code")
		}
		return strings.NewReplacer(`{"id":`, "", "}", "", " \n ", "", "[", "", "]", "").Replace(r.body)
	}
	step := func(sql, anon, user string) {
		t.Helper()
		f.exec(sql)
		if x, y := ids(""), ids(ann); x != anon || y != user {
			t.Errorf("%s: anon %q, user %q, want %q, %q", sql, x, y, anon, user)
		}
		if x := ids(f.svc); x != "1,2,3" {
			t.Errorf("%s: service role %q", sql, x)
		}
	}
	step(`select 1`, "42501", "42501") // a new table is closed
	step(`grant select on t to authenticated`, "42501", "1,2,3")
	step(`grant select on table public.t to anon`, "1,2,3", "1,2,3")
	step(`alter table t enable row level security`, "", "")
	step(`create policy p1 on t for select to authenticated using (a = 1)`, "", "1")
	step(`create policy p2 on public.t using (b = 'y')`, "2", "1,2")
	step(`create policy p3 on t for insert with check (true)`, "2", "1,2")
	step(`create policy r1 on t as restrictive for select to authenticated using (a is not null and a < 2)`, "2", "1")
	step(`create policy r2 on t as restrictive for delete using (false)`, "2", "1")
	step(`drop policy r1 on t`, "2", "1,2")
	step(`create policy p4 on t for select to anon using (not (a = 1))`, "2", "1,2") // NULL is not true
	step(`create policy p5 on t for select to service_role using (true)`, "2", "1,2")
	step(`revoke select on t from anon`, "42501", "1,2")
	step(`drop policy if exists p2 on t; drop policy if exists p2 on t`, "42501", "1")
	step(`alter table t rename to u; create table t (id integer primary key); insert into t values (1), (2), (3)`, "42501", "42501")
	step(`drop table t; alter table u rename to t`, "42501", "1")
	step(`drop table t; create table t (id integer primary key); insert into t values (1), (2), (3); alter table t enable row level security`, "", "")
	step(`alter table t disable row level security`, "42501", "42501")
	step(`grant all on t to anon, authenticated`, "1,2,3", "1,2,3")

	// Names are not case-sensitive in SQLite; the rules must not be lost by that.
	f.exec(`create table Mixed (Id integer primary key); alter table MIXED enable row level security; insert into mixed values (1)`)
	for _, n := range []string{"Mixed", "mixed", "MIXED"} {
		if r := f.do("GET", "/rest/v1/"+n, ann, nil); r.code == 200 && r.body != "[]" {
			t.Errorf("%s: %s", n, r.body)
		}
	}
}

// What cannot be translated is refused, and leaves nothing behind.
func TestRLSRefused(t *testing.T) {
	f := start(t)
	f.exec(`create table t (id integer primary key, a text, j jsonb); insert into t values (1, 'x', '{}'); alter table t enable row level security`)
	for _, e := range []string{
		"my_function(a)", "a ~ 'x'", "a similar to 'x'", "current_setting('request.jwt.claims') = ''", "a in (select a from nope)", "nope = 1",
		"a = (select email from auth.users limit 1)", `exists (select 1 from "auth.users")`, `exists (select 1 from "gobibase.policies")`,
		"exists (select 1 from sqlite_master)", "exists (select 1 from pragma_table_info('t'))", "load_extension('x') is null", "writefile('x', 'y') = 1",
		"a = 'x' or true) or (true", "a = 'x'; drop table t", "random() = 1", "case when true then true end", "a = $1", "a = ?", "id = 1 --", "/* x */", "a", "1",
		"a like 1", "(select true, false)", "id = any (1)", "auth.jwt() -> 'x'", "id = 'abc'", "row(1) = row(1)",
	} {
		for _, form := range []string{"for select using (%s)", "for insert with check (%s)"} {
			sql := "create policy p on t " + fmt.Sprintf(form, e)
			if err := f.s.Exec(context.Background(), sql); err == nil {
				ps, _ := f.s.Policies(context.Background())
				if e != "id = 1 --" {
					t.Errorf("accepted: %s\n%+v", sql, ps)
				}
				f.exec("drop policy if exists p on t")
			}
		}
	}
	for _, s := range []string{
		"create policy p on t to nobody using (true)", "create policy p on t for select with check (true)", "create policy p on t for insert using (true)",
		"create policy p on nope using (true)", "alter table nope enable row level security", "grant all on t to nobody",
		"drop policy nope on t", "create policy p on t using (true) with nonsense", "alter policy p on t using (true)",
	} {
		if err := f.s.Exec(context.Background(), s); err == nil {
			t.Errorf("accepted: %s", s)
		}
	}
	if ps, _ := f.s.Policies(context.Background()); len(ps) != 0 {
		t.Errorf("policies left: %+v", ps)
	}
	f.want("still closed", f.do("GET", "/rest/v1/t", "", nil), 200, "[]")

	// A policy that no longer fits its tables denies.
	f.exec(`create table other (id integer primary key); create policy p on t using (exists (select 1 from other)); insert into other values (1); grant select on other to anon`)
	f.want("open", f.do("GET", "/rest/v1/t?select=id", "", nil), 200, `[{"id":1}]`)
	if err := f.s.Exec(context.Background(), `drop table other`); err == nil {
		if r := f.do("GET", "/rest/v1/t", "", nil); r.code == 200 && r.body != "[]" {
			t.Errorf("a broken policy allows: %s", r.body)
		}
	}
	f.exec(`create table a1 (id integer primary key); create table a2 (id integer primary key); alter table a1 enable row level security; alter table a2 enable row level security;
create policy p on a1 using (id in (select id from a2)); create policy p on a2 using (id in (select id from a1))`)
	f.fails("recursion", f.do("GET", "/rest/v1/a1", "", nil), 500, "42P17")
}

// Internal tables have no name the API would know.
func TestInternalTables(t *testing.T) {
	f := start(t)
	f.exec(rlsSchema)
	f.account("ann@example.com")
	for _, n := range []string{"auth.users", `"auth.users"`, "users", "auth.sessions", "auth.refresh_tokens", "gobibase.tables", "gobibase.policies", "storage.objects", "realtime.messages",
		"sqlite_master", "sqlite_schema", "sqlite_sequence", "main.notes", "temp.x", "pragma_table_info", "json_each", "dbstat", "AUTH.USERS", "auth.users ", "auth%2Eusers", "notes;auth.users", "notes, \"auth.users\""} {
		for _, tok := range []string{"", f.svc} {
			for _, m := range []string{"GET", "POST", "PATCH", "DELETE"} {
				if r := f.do(m, "/rest/v1/"+url.PathEscape(n)+"?id=eq.1", tok, `{"id":1}`); r.code != 404 {
					t.Errorf("%s %s: %d %s", m, n, r.code, r.body)
				}
			}
			for _, q := range []string{"select=*," + n + "(*)", "select=*,x:" + n + "(*)", "select=id," + n + "!inner(*)", "select=*&order=" + n + "(id)"} {
				if r := f.do("GET", "/rest/v1/notes?"+strings.ReplaceAll(url.PathEscape(q), "&amp;", "&"), tok, nil); r.code < 400 {
					t.Errorf("%s: %d %s", q, r.code, r.body)
				}
			}
		}
	}
	for _, s := range []string{"auth", "storage", "main", "gobibase"} {
		for _, h := range []string{"Accept-Profile", "Content-Profile"} {
			m := map[string]string{"Accept-Profile": "GET", "Content-Profile": "POST"}[h]
			if r := f.do(m, "/rest/v1/users", f.svc, `{}`, h, s); r.code != 406 {
				t.Errorf("%s %s: %d", h, s, r.code)
			}
		}
	}
}

func TestTokens(t *testing.T) {
	f := start(t)
	f.exec(rlsSchema)
	now := time.Now()
	valid := gojwt.MapClaims{"sub": annID, "role": "authenticated", "exp": now.Add(time.Hour).Unix()}
	good := sign(valid, secret)
	p := strings.Split(good, ".")
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	admin := b64(`{"sub":"` + annID + `","role":"service_role","exp":9999999999}`)
	for what, tok := range map[string]string{
		"another secret": sign(valid, "another-secret-of-more-than-32-characters"),
		"empty secret":   p[0] + "." + p[1] + ".",
		"changed claims": p[0] + "." + admin + "." + p[2],
		"alg none":       b64(`{"alg":"none","typ":"JWT"}`) + "." + admin + ".",
		"alg None":       b64(`{"alg":"None"}`) + "." + admin + "." + p[2],
		"alg RS256":      b64(`{"alg":"RS256"}`) + "." + admin + "." + p[2],
		"expired":        sign(gojwt.MapClaims{"sub": annID, "role": "service_role", "exp": now.Add(-time.Minute).Unix()}, secret),
		"not yet":        sign(gojwt.MapClaims{"sub": annID, "role": "service_role", "exp": now.Add(2 * time.Hour).Unix(), "nbf": now.Add(time.Hour).Unix()}, secret),
		"garbage":        "x.y.z",
	} {
		if r := f.do("GET", "/rest/v1/notes", tok, nil); r.code != 401 || strings.Contains(r.body, "s1") {
			t.Errorf("%s: REST %d %s", what, r.code, r.body)
		}
		if r := f.do("GET", "/auth/v1/user", tok, nil); r.code < 400 {
			t.Errorf("%s: Auth %d %s", what, r.code, r.body)
		}
		if r := f.do("GET", "/auth/v1/admin/users", tok, nil); r.code < 400 {
			t.Errorf("%s: Auth admin %d %s", what, r.code, r.body)
		}
		if r := f.do("GET", "/storage/v1/bucket", tok, nil); r.code < 400 {
			t.Errorf("%s: Storage %d %s", what, r.code, r.body)
		}
	}
	// Signed with the right key, but for a role that does not exist here.
	for _, role := range []any{"postgres", "supabase_admin", "SERVICE_ROLE", "service_role ", "none", "", 5, nil, []string{"service_role"}} {
		tok := sign(gojwt.MapClaims{"sub": annID, "role": role, "exp": now.Add(time.Hour).Unix()}, secret)
		if r := f.do("GET", "/rest/v1/notes?select=id", tok, nil); r.code == 200 && r.body != "[]" {
			t.Errorf("role %v: %s", role, r.body)
		}
		if r := f.do("GET", "/auth/v1/admin/users", tok, nil); r.code < 400 {
			t.Errorf("role %v: Auth admin %d", role, r.code)
		}
		if r := f.do("GET", "/storage/v1/bucket", tok, nil); r.code == 200 && r.body != "[]" {
			t.Errorf("role %v: Storage %s", role, r.body)
		}
	}
	// What users can write into their profile is no proof of anything.
	a := f.account("eve@example.com")
	f.do("PUT", "/auth/v1/user", a.token, `{"data":{"role":"service_role","sub":"`+annID+`"},"role":"service_role"}`)
	r := f.do("POST", "/auth/v1/token?grant_type=refresh_token", "", map[string]string{"refresh_token": a.refresh})
	f.want("after changing the profile", f.do("GET", "/rest/v1/notes", r.str("access_token"), nil), 200, "[]")
	// A sub that is no UUID is nobody.
	for _, sub := range []string{"", "x", annID + "' or '1'='1", "%"} {
		tok := sign(gojwt.MapClaims{"sub": sub, "role": "authenticated", "exp": now.Add(time.Hour).Unix()}, secret)
		f.want("sub "+sub, f.do("GET", "/rest/v1/notes", tok, nil), 200, "[]")
	}
}

func TestInjection(t *testing.T) {
	f := start(t)
	f.exec(rlsSchema)
	f.exec(`create table "we""ird; drop table notes" (id integer primary key, "a"" or 1=1 --" text, "select" int);
alter table "we""ird; drop table notes" enable row level security;
create policy "p""; drop table notes; --" on "we""ird; drop table notes" using ("a"" or 1=1 --" = 'ok') with check (true);
insert into "we""ird; drop table notes" values (1, 'ok', 1), (2, 'hidden', 2)`)
	ann := testUsers(f.svc, secret)["ann"]
	weird := "/rest/v1/" + url.PathEscape(`we"ird; drop table notes`)
	f.want("odd names", f.do("GET", weird, ann, nil), 200, `[{"id":1,"a\" or 1=1 --":"ok","select":1}]`)
	f.want("odd insert", f.do("POST", weird, ann, `{"id":3,"a\" or 1=1 --":"');drop table notes;--"}`), 201, "")

	evil := []string{`' or '1'='1`, `" or "1"="1`, `1) or (1=1`, `1;drop table notes`, `1--`, `1/*`, `\' or 1=1--`, "1\x00", `') union select secret from notes--`, `?`, `?1`, `$1`, `:a`, `@a`, `%`, `*`}
	for _, e := range evil {
		q := url.QueryEscape(e)
		for _, path := range []string{
			"notes?select=" + q, "notes?select=id:" + q, "notes?select=id::" + q, "notes?select=" + q + ":id", "notes?select=id,comments(" + q + ")", "notes?select=id,comments!" + q + "(id)",
			"notes?id=eq." + q, "notes?title=eq." + q, "notes?title=like." + q, "notes?title=in.(" + q + ")", "notes?" + q + "=eq.1", "notes?or=(" + q + ")", "notes?or=(title.eq." + q + ")",
			"notes?order=" + q, "notes?order=id." + q, "notes?limit=" + q, "notes?offset=" + q, "notes?select=secret->>" + q, "notes?secret->" + q + "=eq.1", "notes?title=is." + q, "notes?" + "title=" + q + ".x",
		} {
			r := f.do("GET", "/rest/v1/"+path, ann, nil)
			if r.code >= 500 && r.code != 501 {
				t.Errorf("%s: %d %s", path, r.code, r.body)
			}
			for _, leak := range []string{"bob private", "bob blue", `"s3"`, `"s4"`, "SQL logic", "near ", "unrecognized token"} {
				if strings.Contains(r.body, leak) {
					t.Errorf("%s shows %q: %s", path, leak, r.body)
				}
			}
		}
		name := strings.ReplaceAll(strings.ReplaceAll(e, `\`, `\\`), `"`, `\"`)
		name = strings.ReplaceAll(name, "\x00", `\u0000`)
		for _, c := range [][2]string{{"notes", `{"` + name + `":1}`}, {"notes?columns=" + q, `{"id":50}`}, {"notes?on_conflict=" + q, `{"id":50}`}} {
			if r := f.do("POST", "/rest/v1/"+c[0], ann, c[1], "Prefer", "resolution=merge-duplicates"); r.code < 400 || r.code >= 500 {
				t.Errorf("%s %s: %d %s", c[0], c[1], r.code, r.body)
			}
		}
		if e != "1\x00" {
			f.do("PATCH", "/rest/v1/notes?id=eq.1", ann, `{"title":"`+name+`"}`)
			if r := f.do("GET", "/rest/v1/notes?select=title&id=eq.1", ann, nil); r.str("0.title") != e {
				t.Errorf("stored %q, got %s", e, r.body)
			}
		}
	}
	r := f.do("GET", "/rest/v1/notes?select=id&order=id", f.svc, nil)
	f.want("all there", r, 200, `[{"id":1},{"id":2},{"id":3},{"id":4},{"id":5}]`)
	f.want("others untouched", f.do("GET", "/rest/v1/notes?select=title&id=eq.3", f.svc, nil), 200, `[{"title":"bob private"}]`)
}

// A view shows what it selects without the policies of its tables, so it needs
// an explicit grant.
func TestViews(t *testing.T) {
	f := start(t)
	f.exec(rlsSchema)
	f.exec(`create view titles as select id, title from notes`)
	f.fails("closed", f.do("GET", "/rest/v1/titles", "", nil), 401, "42501")
	f.want("service role", f.do("GET", "/rest/v1/titles?select=id&order=id&limit=1", f.svc, nil), 200, `[{"id":1}]`)
	f.exec(`grant select on titles to anon`)
	f.want("granted", f.do("GET", "/rest/v1/titles?select=id&order=id&limit=1", "", nil), 200, `[{"id":1}]`)
	if r := f.do("POST", "/rest/v1/titles", f.svc, `{"id":9}`); r.code < 400 {
		t.Errorf("writing to a view: %d", r.code)
	}
}
