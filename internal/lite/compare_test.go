package lite

import (
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func reference(t *testing.T) (*fixture, map[string]string) {
	t.Helper()
	url, envFile := os.Getenv("LITE_REF_URL"), os.Getenv("LITE_REF_ENV")
	if url == "" || envFile == "" {
		t.Skip("LITE_REF_URL and LITE_REF_ENV are not set")
	}
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			env[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return &fixture{T: t, url: url, anon: env["ANON_KEY"], svc: env["SERVICE_ROLE_KEY"]}, env
}

// TestCompare sends the same requests to a server of the official Supabase
// stack and to this one. It needs LITE_REF_URL and LITE_REF_ENV, the path of
// the stack's .env, and works on tables called lt_* there.
func TestCompare(t *testing.T) {
	ref, env := reference(t)
	f := start(t)
	refSQL := func(sql string) {
		t.Helper()
		if r := ref.do("POST", "/pg/query", ref.svc, map[string]string{"query": sql}); r.code != 200 {
			t.Fatalf("reference: %d %s", r.code, r.body)
		}
	}
	const drop = `drop table if exists lt_tag_links, lt_tags, lt_comments, lt_posts, lt_profiles, lt_types, lt_secrets, lt_closed cascade;`
	refSQL(drop)
	t.Cleanup(func() { refSQL(drop) })
	refSQL(compareSchema + `grant all on lt_tag_links, lt_tags, lt_comments, lt_posts, lt_profiles, lt_types, lt_secrets, lt_closed to anon, authenticated, service_role; grant usage on sequence lt_posts_id_seq to authenticated, service_role; notify pgrst, 'reload schema';`)
	f.exec(compareSchema)
	for i := 0; ref.do("GET", "/rest/v1/lt_closed?select=id", ref.svc, nil).code != 200 && i < 40; i++ {
		time.Sleep(250 * time.Millisecond)
	}

	var golden strings.Builder
	n, bad := 0, 0
	for _, line := range restRequests() {
		n++
		x, y := f.request(line, testUsers(f.svc, secret)), ref.request(line, testUsers(ref.svc, env["JWT_SECRET"]))
		if d := differ(x, y); d != "" && line[0] != '~' {
			bad++
			t.Errorf("%s\n   %s\n   lite     %d %s %s\n   official %d %s %s", line, d, x.code, x.header.Get("Content-Range"), x.body, y.code, y.header.Get("Content-Range"), y.body)
		}
		golden.WriteString(line + "\n" + x.golden() + "\n")
	}
	if os.Getenv("LITE_GOLDEN") != "" && bad == 0 {
		if err := os.WriteFile("testdata/rest.golden", []byte(golden.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d requests, %d differ", n, bad)
}

// TestCompareAuth compares the shape of Auth's answers. The users it makes on
// the reference are called lt_* and removed again.
func TestCompareAuth(t *testing.T) {
	ref, env := reference(t)
	f := start(t, "ENABLE_EMAIL_AUTOCONFIRM", env["ENABLE_EMAIL_AUTOCONFIRM"], "ENABLE_ANONYMOUS_USERS", env["ENABLE_ANONYMOUS_USERS"])
	clean := func() {
		r := ref.do("GET", "/auth/v1/admin/users?per_page=1000&filter=lt_", ref.svc, nil)
		users, _ := r.get("users").([]any)
		for _, u := range users {
			if m := u.(map[string]any); strings.HasPrefix(m["email"].(string), "lt_") {
				ref.do("DELETE", "/auth/v1/admin/users/"+m["id"].(string), ref.svc, nil)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	vars := [2]map[string]string{{}, {}}
	// The soft-deleted one no longer has its address.
	t.Cleanup(func() { ref.do("DELETE", "/auth/v1/admin/users/"+vars[1]["b"], ref.svc, nil) })
	n, bad := 0, 0
	for _, line := range strings.Split(compareAuthRequests, "\n") {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		// [name=path,…] who METHOD path [body]
		known := line[0] == '~' // differs on purpose
		p := strings.SplitN(strings.TrimPrefix(line, "~"), " ", 5)
		var out [2]reply
		for i, x := range []*fixture{f, ref} {
			sub := func(s string) string {
				for k, v := range vars[i] {
					s = strings.ReplaceAll(s, "$"+k, v)
				}
				return s
			}
			var body any
			if len(p) == 5 {
				body = sub(p[4])
			}
			token := map[string]string{"anon": "", "svc": x.svc}[p[1]]
			if strings.HasPrefix(p[1], "$") {
				token = sub(p[1])
			}
			out[i] = x.do(p[2], "/auth/v1/"+sub(p[3]), token, body)
			for _, kv := range strings.Split(p[0], ",") {
				if k, path, ok := strings.Cut(kv, "="); ok {
					vars[i][k] = out[i].str(path)
				}
			}
		}
		n++
		x, y := shape("", out[0].json()), shape("", out[1].json())
		if !known && (out[0].code != out[1].code || !reflect.DeepEqual(x, y)) {
			bad++
			var d []string
			for k, v := range x {
				if y[k] != v {
					d = append(d, "lite "+k+"="+v)
				}
			}
			for k, v := range y {
				if x[k] != v {
					d = append(d, "official "+k+"="+v)
				}
			}
			t.Errorf("%s\n   %d / %d\n   %s", line, out[0].code, out[1].code, strings.Join(d, "\n   "))
		}
	}
	t.Logf("%d requests, %d differ", n, bad)
}

// shape lists the paths of a value with their types, and messages as they are.
func shape(path string, v any) map[string]string {
	out := map[string]string{}
	switch x := v.(type) {
	case map[string]any:
		out[path] = "object"
		for k, e := range x {
			for p, t := range shape(path+"."+k, e) {
				out[p] = t
			}
			if s, ok := e.(string); ok && (k == "msg" || k == "error_code" || k == "message" || k == "error" || k == "error_description" || k == "aud" || k == "role" || k == "verification_type") {
				out[path+"."+k] = s
			}
		}
	case []any:
		out[path] = "array"
		if len(x) > 0 {
			for p, t := range shape(path+".0", x[0]) {
				out[p] = t
			}
		}
	default:
		out[path] = fmt.Sprintf("%T", v)
		if b, ok := v.(bool); ok && b {
			out[path] = "true"
		}
	}
	return out
}

const compareAuthRequests = `
- anon GET health
- anon GET settings
- anon GET nope
- anon GET .well-known/jwks.json
- anon POST signup {"email":"lt_a","password":"correct horse"}
~- anon POST signup {"email":"","password":"correct horse","phone":"x"}
- anon POST signup {"email":"lt_a@example.com","password":"x"}
- anon POST signup {"email":"lt_a@example.com"}
- anon POST signup {
- anon POST signup {"email":"lt_a@example.com","password":"correct horse","code_challenge":"x"}
~id=id svc POST admin/users {"email":"lt_a@example.com","password":"correct horse","email_confirm":true,"user_metadata":{"name":"A"}}
- svc POST admin/users {"email":"lt_a@example.com"}
- svc POST admin/users {}
- svc POST admin/users {"email":"lt_b@example.com","password":"x"}
- svc POST admin/users {"email":"lt_b@example.com","ban_duration":"xx"}
b=id svc POST admin/users {"email":"lt_b@example.com","password":"correct horse"}
- anon POST admin/users {"email":"lt_c@example.com"}
- svc GET admin/users/$id
- svc GET admin/users/nope
- svc GET admin/users/99999999-9999-4999-9999-999999999999
- anon POST token?grant_type=password {"email":"lt_b@example.com","password":"correct horse"}
- anon POST token?grant_type=password {"email":"lt_a@example.com","password":"wrong"}
- anon POST token?grant_type=password {"password":"wrong"}
- anon POST token?grant_type=password {"phone":"123","password":"wrong"}
- anon POST token?grant_type=nope {}
- anon POST token {}
t=access_token,r=refresh_token anon POST token?grant_type=password {"email":"lt_a@example.com","password":"correct horse"}
- $t GET user
- anon GET user
- $t PUT user {"data":{"x":1}}
- $t PUT user {"password":"correct horse"}
- $t PUT user {"password":"x"}
- $t PUT user {"email":"lt_b@example.com"}
- $t PUT user {"app_metadata":{"x":1}}
- $t PUT user {"password":"battery staple"}
- $t GET admin/users
r2=refresh_token anon POST token?grant_type=refresh_token {"refresh_token":"$r"}
- anon POST token?grant_type=refresh_token {"refresh_token":"$r"}
- anon POST token?grant_type=refresh_token {"refresh_token":"nope"}
- anon POST token?grant_type=refresh_token {}
- anon POST token?grant_type=pkce {}
- anon POST token?grant_type=pkce {"auth_code":"99999999-9999-4999-9999-999999999999","code_verifier":"x"}
- anon POST recover {}
- anon POST recover {"email":"lt_nobody@example.com"}
- anon POST otp {"email":"lt_nobody@example.com","create_user":false}
- anon POST otp {}
- anon POST resend {"type":"nope","email":"lt_a@example.com"}
- anon POST resend {"type":"signup","email":"lt_nobody@example.com"}
- anon POST resend {"type":"signup"}
- anon POST verify {}
- anon POST verify {"type":"email","token":"123456"}
- anon POST verify {"type":"email","token":"123456","email":"lt_a@example.com"}
- anon POST verify {"type":"email","token_hash":"abc"}
- anon POST verify {"type":"email","token":"1","token_hash":"abc"}
- anon GET verify
- anon GET verify?token=abc
h=hashed_token svc POST admin/generate_link {"type":"recovery","email":"lt_a@example.com"}
- anon POST verify {"type":"recovery","token_hash":"$h"}
- anon POST verify {"type":"recovery","token_hash":"$h"}
o=email_otp svc POST admin/generate_link {"type":"magiclink","email":"lt_a@example.com"}
t=access_token anon POST verify {"type":"magiclink","token":"$o","email":"lt_a@example.com"}
- svc POST admin/generate_link {"type":"signup","email":"lt_c@example.com","password":"correct horse"}
- svc POST admin/generate_link {"type":"signup","email":"lt_a@example.com","password":"correct horse"}
- svc POST admin/generate_link {"type":"invite","email":"lt_d@example.com"}
- svc POST admin/generate_link {"type":"email_change_new","email":"lt_a@example.com","new_email":"lt_e@example.com"}
- svc POST admin/generate_link {"type":"recovery","email":"lt_nobody@example.com"}
- svc POST admin/generate_link {"type":"nope","email":"lt_a@example.com"}
~- svc PUT admin/users/$id {"email":"lt_b@example.com"}
~- svc PUT admin/users/$id {"email":"lt_f@example.com","email_confirm":true}
- svc PUT admin/users/$id {"ban_duration":"1h"}
- anon POST token?grant_type=password {"email":"lt_f@example.com","password":"battery staple"}
- $t GET user
- svc PUT admin/users/$id {"ban_duration":"none","role":"authenticated"}
- $t POST logout?scope=nope
- $t POST logout?scope=local
- $t GET user
- svc DELETE admin/users/$b {"should_soft_delete":true}
~- svc GET admin/users/$b
- svc DELETE admin/users/$id
- svc GET admin/users/$id
- anon GET authorize?provider=google
`

func differ(x, y reply) string {
	if x.code != y.code {
		return "status"
	}
	for _, h := range []string{"Content-Range", "Preference-Applied", "Location"} {
		if x.header.Get(h) != y.header.Get(h) {
			return h + ": " + x.header.Get(h) + " / " + y.header.Get(h)
		}
	}
	if a, b := strings.Split(x.header.Get("Content-Type"), ";")[0], strings.Split(y.header.Get("Content-Type"), ";")[0]; a != b && x.code != http.StatusNoContent {
		return "Content-Type: " + a + " / " + b
	}
	if strings.Contains(y.header.Get("Content-Type"), "csv") && x.body != y.body || !reflect.DeepEqual(x.json(), y.json()) {
		return "body"
	}
	return ""
}

const compareSchema = `
create table lt_profiles (id uuid primary key, name text not null, age int, vip boolean default false, unique (name));
create table lt_posts (
  id bigint generated by default as identity primary key,
  owner uuid not null default auth.uid() references lt_profiles (id) on delete cascade,
  reviewer uuid, title text not null, body text, score numeric default 0, meta jsonb default '{}',
  published boolean not null default false, created_at timestamptz not null default now(),
  constraint lt_posts_reviewer_fkey foreign key (reviewer) references lt_profiles (id),
  constraint lt_posts_score check (score >= 0));
create table lt_comments (id int primary key, post_id bigint references lt_posts (id) on delete cascade, author uuid references lt_profiles (id), text text);
create table lt_tags (id int primary key, label text unique);
create table lt_tag_links (post_id bigint references lt_posts (id) on delete cascade, tag_id int references lt_tags (id), primary key (post_id, tag_id));
create table lt_types (id int primary key, t text, vc varchar(5), i int, b bigint, n numeric, r real, d double precision, f boolean, j json, jb jsonb, u uuid, ts timestamptz, tn timestamp, dt date);
create table lt_secrets (id int primary key, owner uuid, secret text);
create table lt_closed (id int primary key, x text);
insert into lt_profiles (id, name, age, vip) values
  ('11111111-1111-1111-1111-111111111111', 'ann', 30, true),
  ('22222222-2222-2222-2222-222222222222', 'bob', 25, false),
  ('33333333-3333-3333-3333-333333333333', 'cy', null, null);
insert into lt_posts (id, owner, reviewer, title, body, score, meta, published, created_at) values
  (1, '11111111-1111-1111-1111-111111111111', '22222222-2222-2222-2222-222222222222', 'First', 'hello', 1.5, '{"a":1,"tags":["x","y"],"deep":{"k":"v"}}', true, '2024-01-01T10:00:00Z'),
  (2, '11111111-1111-1111-1111-111111111111', null, 'Second', null, 3, '{"a":2}', false, '2024-01-02T10:00:00.123456Z'),
  (3, '22222222-2222-2222-2222-222222222222', '11111111-1111-1111-1111-111111111111', 'Third 100%', 'x, "y"', 0, '{"a":null}', true, '2024-01-03T12:00:00+02:00'),
  (4, '22222222-2222-2222-2222-222222222222', null, 'secret_plan', 'psst', 7, null, false, '2024-01-04T00:00:00Z');
insert into lt_comments (id, post_id, author, text) values (1, 1, '22222222-2222-2222-2222-222222222222', 'nice'), (2, 1, '11111111-1111-1111-1111-111111111111', 'thanks'), (3, 4, '22222222-2222-2222-2222-222222222222', 'note'), (4, null, null, 'orphan');
insert into lt_tags (id, label) values (1, 'go'), (2, 'sql'), (3, 'web');
insert into lt_tag_links (post_id, tag_id) values (1, 1), (1, 2), (3, 2), (4, 3);
insert into lt_types (id, t, vc, i, b, n, r, d, f, j, jb, u, ts, tn, dt) values
  (1, 'é "q"', 'abcde', 7, 9007199254740993, 12.25, 1.5, 0.1, true, '{"b":1,"a":[1,2]}', '{"b":1,"a":[1,2]}', '44444444-4444-4444-4444-444444444444', '2024-02-29T23:59:59.5+01:00', '2024-02-29T23:59:59', '2024-02-29'),
  (2, null, null, null, null, null, null, null, null, null, null, null, null, null, null);
insert into lt_secrets (id, owner, secret) values (1, '11111111-1111-1111-1111-111111111111', 'ann secret'), (2, '22222222-2222-2222-2222-222222222222', 'bob secret');
alter table lt_profiles enable row level security;
alter table lt_posts enable row level security;
alter table lt_comments enable row level security;
alter table lt_tags enable row level security;
alter table lt_tag_links enable row level security;
alter table lt_types enable row level security;
alter table lt_secrets enable row level security;
alter table lt_closed enable row level security;
create policy "all read" on lt_profiles for select using (true);
create policy "own" on lt_profiles for all to authenticated using ((select auth.uid()) = id) with check ((select auth.uid()) = id);
create policy "read" on lt_posts for select using (published or owner = auth.uid());
create policy "add" on lt_posts for insert to authenticated with check (owner = auth.uid());
create policy "change" on lt_posts for update to authenticated using (owner = auth.uid());
create policy "remove" on lt_posts for delete to authenticated using (owner = auth.uid());
create policy "no spam" on lt_posts as restrictive for insert to authenticated with check (title <> 'spam');
create policy "of visible posts" on lt_comments for select using (exists (select 1 from lt_posts p where p.id = post_id));
create policy "comment" on lt_comments for insert to authenticated with check (author = auth.uid() and post_id in (select id from lt_posts));
create policy "tags" on lt_tags for select to anon, authenticated using (true);
create policy "links" on lt_tag_links for select using (true);
create policy "types" on lt_types for all using (true) with check (true);
create policy "secret read" on lt_secrets for select using (owner = auth.uid());
create policy "secret add" on lt_secrets for insert with check (true);
create policy "secret change" on lt_secrets for update using (true);
`

const compareRequests = `
# columns, aliases, casts, JSON
svc GET lt_posts?order=id
svc GET lt_posts?select=id,title&order=id.desc
svc GET lt_posts?select=nr:id,name:title&order=id&limit=2
svc GET lt_posts?select=id::text,score::int&order=id
svc GET lt_posts?select=id,a:meta->a,deep:meta->deep->>k,meta->tags->0&order=id
svc GET lt_posts?select=meta->>a&order=id
svc GET lt_posts?select=nope
svc GET lt_nope
svc GET lt_posts?select=id&nope=eq.1
svc GET lt_types?order=id
svc GET lt_types?select=t,vc,j,jb,ts,tn,dt&id=eq.1
~svc GET lt_types?select=ts::date,b::text,f::text,jb::text&id=eq.1
# operators
svc GET lt_posts?select=id&id=eq.1
svc GET lt_posts?select=id&id=neq.1&order=id
svc GET lt_posts?select=id&id=gt.1&id=lte.3&order=id
svc GET lt_posts?select=id&title=like.*ir*&order=id
svc GET lt_posts?select=id&title=ilike.*IR*&order=id
svc GET lt_posts?select=id&title=like.secret_plan
svc GET lt_posts?select=id&title=like.*100%25
svc GET lt_posts?select=id&body=is.null&order=id
svc GET lt_posts?select=id&body=not.is.null&order=id
svc GET lt_posts?select=id&published=is.true&order=id
svc GET lt_posts?select=id&published=eq.true&order=id
svc GET lt_posts?select=id&id=in.(1,3,9)&order=id
svc GET lt_posts?select=id&title=in.("Third%20100%25",First)&order=id
svc GET lt_posts?select=id&id=in.()&order=id
svc GET lt_posts?select=id&id=not.in.(1,3)&order=id
svc GET lt_posts?select=id&or=(id.eq.1,title.eq.Second)&order=id
svc GET lt_posts?select=id&or=(id.eq.1,and(id.gt.2,published.is.true))&order=id
svc GET lt_posts?select=id&not.or=(id.eq.1,id.eq.2)&order=id
svc GET lt_posts?select=id&and=(id.gte.2,id.not.eq.3)&order=id
svc GET lt_posts?select=id&meta->>a=eq.1
svc GET lt_posts?select=id&meta->a=eq.2
svc GET lt_posts?select=id&meta->a=gt.1&order=id
svc GET lt_posts?select=id&meta->deep->>k=eq.v
svc GET lt_posts?select=id&meta=cs.{"a":1}
svc GET lt_posts?select=id&score=gte.1.5&order=id
svc GET lt_posts?select=id&created_at=gt.2024-01-02T10:00:00Z&order=id
svc GET lt_posts?select=id&created_at=eq.2024-01-03T10:00:00%2B00:00
svc GET lt_posts?select=id&owner=eq.11111111-1111-1111-1111-111111111111&order=id
svc GET lt_posts?select=id&owner=eq.nope
svc GET lt_posts?select=id&id=eq.abc
svc GET lt_posts?select=id&id=foo.1
svc GET lt_posts?select=id&published=eq.maybe
svc GET lt_posts?select=id&score=isdistinct.0&order=id
svc GET lt_posts?select=id&title=eq(any).{First,Second}&order=id
svc GET lt_posts?select=id&title=like(any).{F*,S*}&order=id
svc GET lt_posts?select=id&title=eq.x'%20or%201=1--
svc GET lt_types?select=id&dt=eq.2024-02-29
svc GET lt_types?select=id&i=lt.8
~svc GET lt_posts?select=id&title=fts.first
# order, limit, range, count
svc GET lt_profiles?select=name&order=age
svc GET lt_profiles?select=name&order=age.desc
svc GET lt_profiles?select=name&order=age.desc.nullslast,name.asc
svc GET lt_profiles?select=name&order=age.nullsfirst
~svc GET lt_posts?select=id&order=meta->a,id.desc
svc GET lt_posts?select=id&order=id&limit=2&offset=1
svc GET lt_posts?select=id&order=id - | Range: 1-2
svc GET lt_posts?select=id&order=id&limit=2 - | Prefer: count=exact
svc GET lt_posts?select=id&order=id&offset=3 - | Prefer: count=exact
svc GET lt_posts?select=id&order=id&offset=30 - | Prefer: count=exact
svc GET lt_posts?select=id&limit=-1
svc GET lt_posts?select=id&limit=0
svc HEAD lt_posts?select=id&id=gt.1 - | Prefer: count=exact
svc GET lt_posts?select=id&order=nope
svc GET lt_posts?id=eq.1 - | Accept: application/vnd.pgrst.object+json
svc GET lt_posts?select=id - | Accept: application/vnd.pgrst.object+json
svc GET lt_posts?id=eq.99 - | Accept: application/vnd.pgrst.object+json
svc GET lt_posts?select=id,title,body&order=id - | Accept: text/csv
svc GET lt_profiles?order=name - | Accept: application/vnd.pgrst.array+json;nulls=stripped
# embedding
svc GET lt_posts?select=id,lt_comments(id,text)&order=id
svc GET lt_comments?select=id,lt_posts(title)&order=id
svc GET lt_comments?select=id,post:lt_posts(title,owner)&order=id
svc GET lt_comments?select=id,...lt_posts(title)&order=id
svc GET lt_posts?select=id,lt_profiles(name)
svc GET lt_posts?select=id,lt_profiles!lt_posts_owner_fkey(name)&order=id
svc GET lt_posts?select=id,owner(name),rev:reviewer(name)&order=id
svc GET lt_posts?select=id,reviewer:lt_profiles!reviewer(name)&order=id
svc GET lt_posts?select=id,lt_tags(label)&order=id
svc GET lt_tags?select=label,lt_posts(id)&order=id&lt_posts.order=id.desc
svc GET lt_posts?select=id,lt_comments!inner(id)&order=id
svc GET lt_posts?select=id,lt_comments!inner(id)&lt_comments.text=eq.nice
svc GET lt_posts?select=id,lt_comments(id)&lt_comments.text=eq.nice&order=id
svc GET lt_posts?select=id,lt_comments(id)&lt_comments.order=id.desc&lt_comments.limit=1&order=id
svc GET lt_posts?select=id,lt_comments(count)&order=id
svc GET lt_posts?select=count
svc GET lt_posts?select=n:count&published=is.true - | Prefer: count=exact
anon GET lt_posts?select=id,n:lt_comments(count),lt_tags(count)&order=id
svc GET lt_posts?select=id,lt_comments(count)&lt_comments.id=gt.1&order=id
svc GET lt_posts?select=id&lt_comments=not.is.null&order=id
svc GET lt_posts?select=id,lt_comments()&lt_comments=not.is.null&order=id
svc GET lt_posts?select=id,lt_comments()&lt_comments=is.null&order=id
svc GET lt_profiles?select=name,lt_posts!lt_posts_owner_fkey(id,lt_comments(text,lt_profiles(name)))&order=name&lt_posts.order=id
svc GET lt_comments?select=id,lt_posts(title)&order=lt_posts(title).desc.nullslast,id
svc GET lt_posts?select=id,lt_types(id)
svc GET lt_posts?select=id,nope(id)
svc GET lt_posts?select=id,lt_tags!inner(label)&lt_tags.label=eq.sql&order=id
# reading through policies
anon GET lt_posts?select=id&order=id
ann GET lt_posts?select=id&order=id
bob GET lt_posts?select=id&order=id - | Prefer: count=exact
anon GET lt_comments?select=id&order=id
bob GET lt_comments?select=id,lt_posts(id,title)&order=id
anon GET lt_tags?select=label,lt_posts(id)&order=id&lt_posts.order=id
anon GET lt_tags?select=label,lt_posts!inner(id)&order=id&lt_posts.order=id
anon GET lt_posts?select=id&title=eq.secret_plan
anon GET lt_closed
ann GET lt_closed
ann GET lt_secrets
anon GET lt_secrets
# writes
ann POST lt_posts {"id":10,"title":"mine"}
ann GET lt_posts?select=id,owner,title,score,meta,published&id=eq.10
ann POST lt_posts?select=id,owner,title {"id":11,"title":"mine too"} | Prefer: return=representation
ann POST lt_posts {"id":12,"title":"x"} | Prefer: return=headers-only
ann POST lt_posts {"id":13,"title":"for bob","owner":"22222222-2222-2222-2222-222222222222"}
~ann POST lt_posts {"id":13,"title":"spam"}
anon POST lt_posts {"id":13,"title":"anonymous","owner":"22222222-2222-2222-2222-222222222222"}
ann POST lt_posts {"id":10,"title":"again"}
~ann POST lt_posts {"id":14}
ann POST lt_posts {"id":14,"title":"t","nope":1}
ann POST lt_posts {"id":14,"title":"t","score":-1}
ann POST lt_posts {"id":14,"title":"t","reviewer":"99999999-9999-9999-9999-999999999999"}
ann POST lt_posts {"id":"abc","title":"t"}
ann POST lt_posts {"id":14,
ann POST lt_posts []
ann POST lt_posts?select=id,title [{"id":20,"title":"a"},{"id":21,"title":"b"}] | Prefer: return=representation
ann POST lt_posts [{"id":22,"title":"a"},{"id":23}]
ann POST lt_posts?columns=id,title&select=id,title,body [{"id":22,"title":"a","body":"dropped"}] | Prefer: return=representation
ann POST lt_posts?columns=id,title,score&select=id,score [{"id":24,"title":"a"}] | Prefer: return=representation, missing=default
svc POST lt_types?select=* {"id":3,"t":"x","vc":"toolong"} | Prefer: return=representation
svc POST lt_types?select=* {"id":3,"t":"x","vc":"abc","i":"5","n":1.10,"f":"yes","j":{"z":1},"jb":[1,{"b":2,"a":1}],"u":"AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA","ts":"2024-05-05 05:05","dt":"2024-05-05"} | Prefer: return=representation
svc POST lt_types {"id":4,"f":"perhaps"}
svc POST lt_types {"id":4,"ts":"yesterdayish"}
svc POST lt_types {"id":4,"i":1.5}
svc POST lt_types {"id":4,"u":"x"}
svc POST lt_tags?select=* id,label%0A | Prefer: return=representation
svc POST lt_tags {"id":4,"label":"go"}
svc POST lt_tag_links {"post_id":1,"tag_id":99}
# upsert
svc POST lt_tags?select=* {"id":1,"label":"golang"} | Prefer: return=representation,resolution=merge-duplicates
svc POST lt_tags?select=* [{"id":1,"label":"ignored"},{"id":5,"label":"new"}] | Prefer: return=representation,resolution=ignore-duplicates
svc POST lt_tags?on_conflict=label&select=* [{"id":6,"label":"sql"}] | Prefer: return=representation,resolution=ignore-duplicates
svc POST lt_tags?on_conflict=nope {"id":6,"label":"sql"} | Prefer: resolution=merge-duplicates
svc POST lt_types?on_conflict=t {"id":6} | Prefer: resolution=merge-duplicates
svc PUT lt_tags?id=eq.7 {"id":7,"label":"put"} | Prefer: return=representation
svc PUT lt_tags?id=eq.7 {"id":8,"label":"put"}
ann POST lt_posts?select=id,title {"id":10,"title":"upserted"} | Prefer: return=representation,resolution=merge-duplicates
bob POST lt_posts?select=id,title {"id":10,"title":"stolen"} | Prefer: return=representation,resolution=merge-duplicates
bob POST lt_posts {"id":2,"title":"stolen","owner":"22222222-2222-2222-2222-222222222222"} | Prefer: resolution=merge-duplicates
bob POST lt_posts {"id":2,"title":"probe"} | Prefer: resolution=ignore-duplicates
# update and delete
ann PATCH lt_posts?id=eq.1&select=id,title,score {"title":"First!","score":2.5} | Prefer: return=representation
ann PATCH lt_posts?id=eq.3 {"title":"hacked"} | Prefer: return=representation
ann PATCH lt_posts?id=eq.3 {"title":"hacked"}
ann PATCH lt_posts?id=in.(1,2,3,4)&select=id&order=id {"score":5} | Prefer: return=representation,count=exact
ann PATCH lt_posts?id=eq.1 {"owner":"22222222-2222-2222-2222-222222222222"}
ann PATCH lt_posts?id=eq.1 {} | Prefer: return=representation
ann PATCH lt_posts?id=eq.1 {"nope":1}
ann PATCH lt_posts?id=eq.999 {"title":"x"} | Prefer: return=representation
ann PATCH lt_posts?id=in.(1,2) {"title":"x"} | Prefer: return=representation; Accept: application/vnd.pgrst.object+json
ann PATCH lt_posts?id=eq.1&select=id,title {"title":"one"} | Prefer: return=representation; Accept: application/vnd.pgrst.object+json
ann PATCH lt_posts {"title":"all"}
svc PATCH lt_tags?id=eq.2 {"label":"golang"}
svc GET lt_posts?select=id,title,owner&order=id
anon DELETE lt_posts?id=eq.1 - | Prefer: return=representation
ann DELETE lt_posts?id=eq.3 - | Prefer: return=representation
ann DELETE lt_posts?id=in.(20,21,3)&select=id&order=id - | Prefer: return=representation,count=exact
ann DELETE lt_posts?id=eq.22
ann DELETE lt_posts
svc DELETE lt_tags?id=eq.1
# secrets: anybody may update, only owners may read
ann PATCH lt_secrets?id=eq.2 {"secret":"x"}
ann PATCH lt_secrets?id=eq.2 {"secret":"x"} | Prefer: return=representation
ann PATCH lt_secrets?secret=eq.bob%20secret {"secret":"x"}
ann POST lt_secrets {"id":3,"owner":"22222222-2222-2222-2222-222222222222","secret":"planted"}
ann POST lt_secrets {"id":4,"owner":"22222222-2222-2222-2222-222222222222","secret":"planted"} | Prefer: return=representation
ann POST lt_secrets {"id":2,"owner":"11111111-1111-1111-1111-111111111111","secret":"mine now"} | Prefer: resolution=merge-duplicates
svc GET lt_secrets?order=id
# comments: the check reads another table with its own policies
ann POST lt_comments {"id":10,"post_id":3,"author":"11111111-1111-1111-1111-111111111111","text":"on a public post"}
ann POST lt_comments {"id":11,"post_id":4,"author":"11111111-1111-1111-1111-111111111111","text":"on a hidden post"}
ann POST lt_comments {"id":11,"post_id":3,"author":"22222222-2222-2222-2222-222222222222","text":"as bob"}
# rpc, root and odd things
~svc POST rpc/lt_nope {}
svc GET lt_posts?select=id,title&order=id;drop%20table%20lt_posts
svc GET lt_posts?select=id"
svc GET lt_posts?select=id&id=eq.1&id=eq.1);drop
svc OPTIONS lt_posts
svc GET lt_posts/1
`
