package litedb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func open(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestScripts(t *testing.T) {
	db, ctx := open(t), context.Background()
	err := db.Exec(ctx, `
begin;
create table public.Teams (id bigint generated always as identity primary key, name text not null default 'x'::text);
create table if not exists posts (
  id uuid primary key default gen_random_uuid(),
  user_id uuid references auth.users (id) on delete cascade default auth.uid(),
  team bigint references public.teams (id),
  ok boolean default true, data jsonb default '{}'::jsonb,
  at timestamp with time zone default timezone('utc'::text, now()) not null,
  at2 timestamptz default now()
);
alter table public.posts enable row level security;
create policy "own ""rows""" on public.posts for all to authenticated using ((select auth.uid()) = user_id) with check (auth.uid() = user_id and coalesce(ok, false));
grant select on table teams to anon, authenticated;
insert into teams (name) values ('it''s; fine');
insert into posts (id, team, ok, at2) values ('A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11', 1, 'yes', current_timestamp);
commit;`)
	if err != nil {
		t.Fatal(err)
	}
	cols, rows, err := db.Query(ctx, "select id, ok, at, typeof(at2), team from public.posts where team = ?", 1)
	if err != nil || len(cols) != 5 || len(rows) != 1 {
		t.Fatal(cols, rows, err)
	}
	if rows[0][0] != "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11" || rows[0][1] != true || !strings.HasSuffix(rows[0][2].(string), "+00:00") {
		t.Error("values are not in their stored form:", rows[0])
	}
	for sql, want := range map[string]string{
		"attach 'x' as y":                                                               "0A000",
		"pragma writable_schema = 1":                                                    "0A000",
		"pragma journal_mode(delete)":                                                   "0A000",
		"create temp table x (a int)":                                                   "0A000",
		"create function f() returns int":                                               "0A000",
		"vacuum into '/tmp/x'":                                                          "0A000",
		`delete from "goatbase.policies"`:                                               "42501",
		"drop table auth.users":                                                         "42501",
		"alter table auth.users drop column x":                                          "42501",
		"alter table storage.objects disable row level security":                        "42501",
		"create policy x on auth.users using (true)":                                    "42501",
		"create table e (a mood)":                                                       "42704",
		"create table e (a boolean default 'true')":                                     "42804",
		"insert into posts (id) values ('nope')":                                        "22P02",
		"create policy a on posts using (auth.uid() = team)":                            "42883",
		"create policy a on posts using (nope = 1)":                                     "42703",
		"create policy a on posts using (user_id = 'nope')":                             "22P02",
		"create policy a on posts using (pg_sleep(1) is null)":                          "0A000",
		"create policy a on posts using (team::text = '1' and lag(1))":                  "0A000",
		"create policy a on posts using (exists (select 1 from missing))":               "42P01",
		"create policy a on posts using (exists (select 1 from auth.users where true))": "42501",
		"create policy a on posts to nobody using (true)":                               "42704",
		"create policy a on posts for insert using (true)":                              "42601",
		"create policy a on posts for select with check (true)":                         "42601",
		"create policy a on posts using (true) or 1=1":                                  "42601",
		"create policy a on posts using (team)":                                         "42804",
		`create policy "own ""rows""" on posts using (true)`:                            "42710",
		"drop policy nope on posts":                                                     "42704",
		"alter table posts drop column user_id":                                         "2BP01",
		"alter table posts rename column ok to fine":                                    "2BP01",
	} {
		_, _, err := db.Query(ctx, sql)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %s", sql, err, want)
		}
	}
	// A new table of the same name must not inherit rules or grants.
	if err := db.Exec(ctx, "drop table posts; drop table teams; create table teams (id integer primary key); alter table teams rename to t2"); err != nil {
		t.Fatal(err)
	}
	if db.Schema().Allowed(&Caller{Role: "anon"}, db.Schema().Tables["t2"], "SELECT") == nil {
		t.Error("a recreated table kept its grant")
	}
	if len(db.Schema().Policies()) != 0 {
		t.Error("policies of a dropped table are left")
	}
}

func TestLike(t *testing.T) {
	for _, c := range []struct {
		s, p string
		fold bool
		want bool
	}{
		{"abc", "a%", false, true}, {"abc", "A%", false, false}, {"abc", "A%", true, true}, {"a%c", `a\%c`, false, true}, {"abc", `a\%c`, false, false},
		{"çok", "_ok", false, true}, {"", "%", false, true}, {"abcabc", "%bc", false, true}, {"ab", "a_b", false, false}, {"a\nb", "a%b", false, true},
	} {
		if like(c.s, c.p, c.fold) != c.want {
			t.Errorf("%q like %q", c.s, c.p)
		}
	}
}
