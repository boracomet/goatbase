//go:build compat

package realtime

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const setupSQL = `
set client_min_messages = error;
drop table if exists public.rl_items, public.rl_secret, public.rl_wide, public.rl_trig;
drop function if exists public.rl_notify();
create table public.rl_items (id int primary key, name text, qty int, tags text[], meta jsonb);
create table public.rl_secret (id int primary key, owner uuid, note text);
create table public.rl_wide (id int primary key, a bool, b numeric(10,2), c timestamptz, d date, e uuid, f float8, g bytea, h bigint, big text, "Qüoted" varchar(20));
create table public.rl_trig (id int primary key, name text);
alter table public.rl_items replica identity full;
alter table public.rl_secret enable row level security;
create policy rl_own on public.rl_secret for select to authenticated using (owner = auth.uid());
grant all on public.rl_items, public.rl_secret, public.rl_wide to anon, authenticated, service_role;
revoke all on public.rl_trig from anon, authenticated;
alter publication supabase_realtime add table public.rl_items, public.rl_secret, public.rl_wide, public.rl_trig;
create function public.rl_notify() returns trigger language plpgsql security definer as $$
begin
  perform realtime.broadcast_changes('rl_all_trig', tg_op, tg_op, tg_table_name, tg_table_schema, new, old);
  return null;
end $$;
create trigger rl_trig after insert or update or delete on public.rl_trig for each row execute function public.rl_notify();
do $$ declare p record; begin
  for p in select policyname from pg_policies where schemaname = 'realtime' and tablename = 'messages' and policyname like 'rl\_%' loop
    execute format('drop policy %I on realtime.messages', p.policyname);
  end loop;
end $$;
create policy rl_read on realtime.messages for select to authenticated using (
  realtime.topic() like 'rl\_all%' or (realtime.topic() like 'rl\_ro%')
  or (realtime.topic() like 'rl\_bc%' and extension = 'broadcast')
  or (realtime.topic() like 'rl\_pr%' and extension = 'presence')
  or (realtime.topic() like 'rl\_alice%' and auth.uid() = '` + alice + `'));
create policy rl_write on realtime.messages for insert to authenticated with check (
  realtime.topic() like 'rl\_all%' or (realtime.topic() like 'rl\_bc%' and extension = 'broadcast')
  or (realtime.topic() like 'rl\_alice%' and auth.uid() = '` + alice + `'));
`

const teardownSQL = `
set client_min_messages = error;
drop table if exists public.rl_items, public.rl_secret, public.rl_wide, public.rl_trig;
drop function if exists public.rl_notify();
drop policy if exists rl_read on realtime.messages;
drop policy if exists rl_write on realtime.messages;
delete from realtime.messages where topic like 'rl\_%';
`

var setupDone time.Time

func TestMain(m *testing.M) {
	t := fatal{}
	var used []*target
	for _, s := range []*target{official, goatbase} {
		if o := os.Getenv("ONLY"); o == "" || o == s.name {
			used = append(used, s)
			s.sql(t, setupSQL)
		}
	}
	setupDone = time.Now()
	code := m.Run()
	for _, s := range used {
		s.sql(t, teardownSQL)
	}
	os.Exit(code)
}

func broadcast(event, payload string) string {
	return `{"type":"broadcast","event":"` + event + `","payload":` + payload + `}`
}

func TestBroadcast(t *testing.T) {
	compare(t, "text", func(r *run) {
		a, b := r.dial("a", "1.0.0"), r.dial("b", "2.0.0")
		a.join("1", "rl_b1", `{"broadcast":{"ack":true}}`)
		b.join("1", "rl_b1", `{"broadcast":{"self":true}}`)
		a.expect(1)
		b.expect(1)
		a.send("1", "2", "realtime:rl_b1", "broadcast", broadcast("x", `{"a":[1,2.5],"ü":"ş<>&"}`))
		a.expect(1)
		b.expect(1)
		b.send("1", "2", "realtime:rl_b1", "broadcast", broadcast("y", `{"b":1}`))
		a.expect(1)
		b.expect(1)
		b.send("1", "3", "realtime:rl_b1", "broadcast", `{"free":"form"}`)
		a.expect(1)
		b.expect(1)
		a.quiet(quiet)
		b.quiet(quiet)
	})
	compare(t, "binary", func(r *run) {
		a, b, c := r.dial("a", "2.0.0"), r.dial("b", "2.0.0"), r.dial("c", "1.0.0")
		a.join("1", "rl_b2", `{"broadcast":{"ack":true,"self":true}}`)
		b.join("1", "rl_b2", `{}`)
		c.join("1", "rl_b2", `{}`)
		a.expect(1)
		b.expect(1)
		c.expect(1)
		a.binary("1", "2", "rl_b2", "json", "", 1, `{"a":1}`)
		a.expectAny(2)
		b.expect(1)
		c.expect(1)
		a.binary("1", "3", "rl_b2", "json", `{"k":"v","n":1}`, 1, `[1,2]`)
		a.expectAny(2)
		b.expect(1)
		c.expect(1)
		a.binary("1", "4", "rl_b2", "bin", "", 0, "\x00\x01\xff")
		a.expectAny(2)
		b.expect(1)
		a.binary("1", "5", "rl_b2", "badjson", "", 1, `{nope`)
		a.expectAny(2)
		b.expect(1)
		c.quiet(quiet)
		b.quiet(quiet)
	})
	compare(t, "payload_size", func(r *run) {
		a, b := r.dial("a", "2.0.0"), r.dial("b", "2.0.0")
		a.join("1", "rl_b3", `{"broadcast":{"ack":true}}`)
		b.join("1", "rl_b3", `{}`)
		a.expect(1)
		b.expect(1)
		a.send("1", "2", "realtime:rl_b3", "broadcast", broadcast("x", `{"a":"`+strings.Repeat("x", 3001000)+`"}`))
		a.expect(1)
		a.binary("1", "3", "rl_b3", "x", "", 0, strings.Repeat("x", 3001000))
		a.expect(1)
		b.quiet(quiet)
	})
	compare(t, "http", func(r *run) {
		a, b := r.dial("a", "2.0.0"), r.dial("b", "1.0.0")
		tok := userToken(alice, time.Hour)
		a.send("1", "1", "realtime:rl_all_http", "phx_join", `{"config":{"private":true},"access_token":"`+tok+`"}`)
		b.join("1", "rl_all_http", `{}`)
		a.expect(1)
		b.expect(1)
		js := "application/json"
		auth := map[string]string{"Authorization": "Bearer " + tok}
		r.http("POST", "/api/broadcast", "", js, `{"messages":[{"topic":"rl_all_http","event":"e1","payload":{"n":1}},{"topic":"rl_all_http","event":"e2","payload":{"n":2},"private":false}]}`)
		b.expect(2)
		r.httpH("POST", "/api/broadcast", "", js, `{"messages":[{"topic":"rl_all_http","event":"e3","payload":{"n":3},"private":true}]}`, auth)
		a.expect(1)
		r.http("POST", "/api/broadcast", "", js, `{"messages":[{"topic":"rl_all_http","event":"e4","payload":{"n":4},"private":true}]}`)
		r.http("POST", "/api/broadcast", dotenv["SERVICE_ROLE_KEY"], js, `{"messages":[{"topic":"rl_all_http","event":"e5","payload":{"n":5},"private":true}]}`)
		a.expect(1)
		a.quiet(quiet)
		b.quiet(quiet)
		for _, body := range []string{`{}`, `{"messages":[]}`, `{"messages":null}`, `{"messages":"x"}`, `{"messages":["x"]}`, `{"messages":[{}]}`,
			`{"messages":[{"topic":1,"event":"e","payload":"text"},{"topic":"t","event":"e","payload":{}}]}`,
			`{"messages":[{"topic":"t","event":"","payload":{},"private":"x"}]}`, `{"messages":{"0":{"topic":"t","event":"e","payload":{}}}}`,
			`{"messages":[{"topic":"t","event":"e","payload":{"a":"` + strings.Repeat("x", 3001000) + `"}}]}`, `[]`, `{nope`, ``} {
			r.http("POST", "/api/broadcast", "", js, body)
		}
		r.http("POST", "/api/broadcast", "", "text/plain", `{}`)
		for _, h := range []string{"Bearer x", "Bearer " + userToken(alice, -time.Hour), "Basic x"} {
			r.httpH("POST", "/api/broadcast", "", js, `{"messages":[]}`, map[string]string{"Authorization": h})
		}
	})
	compare(t, "http_single", func(r *run) {
		a, b := r.dial("a", "2.0.0"), r.dial("b", "1.0.0")
		tok := userToken(alice, time.Hour)
		a.join("1", "rl_all_one", `{}`)
		b.send("1", "1", "realtime:rl_all_one", "phx_join", `{"config":{"private":true},"access_token":"`+tok+`"}`)
		a.expect(1)
		b.expect(1)
		js := "application/json"
		auth := map[string]string{"Authorization": "Bearer " + tok}
		r.http("POST", "/api/broadcast/rl_all_one/events/e1", "", js, `{"n":1}`)
		a.expect(1)
		r.http("POST", "/api/broadcast/rl_all_one/events/e2", "", "application/octet-stream", "\x01\x02")
		a.expect(1)
		r.httpH("POST", "/api/broadcast/rl_all_one/events/e3?private=true", "", js, `[1]`, auth)
		b.expect(1)
		r.http("POST", "/api/broadcast/rl_all_one/events/e4?private=true", "", js, `{"n":1}`)
		r.http("POST", "/api/broadcast/rl_all_one/events/e5", "", "text/plain", `x`)
		r.http("POST", "/api/broadcast/rl_all_one/events/e6", "", js, `{nope`)
		r.http("POST", "/api/broadcast/rl_all_one/events/e7", "", js, ``)
		r.http("POST", "/api/broadcast/rl_all_one/events/e8?private=x", "", js, `{}`)
		r.http("POST", "/api/broadcast/rl_all_one/events/e9?persist=true", "", js, `{}`)
		a.collect(1, time.Second, false)
		a.quiet(quiet)
		b.quiet(quiet)
	})
	compare(t, "database", func(r *run) {
		tok := userToken(alice, time.Hour)
		a, b, c := r.dial("a", "2.0.0"), r.dial("b", "1.0.0"), r.dial("c", "2.0.0")
		join := `{"config":{"private":true},"access_token":"` + tok + `"}`
		a.send("1", "1", "realtime:rl_all_trig", "phx_join", join)
		b.send("1", "1", "realtime:rl_all_trig", "phx_join", join)
		c.join("1", "rl_all_trig", `{}`)
		a.expect(1)
		b.expect(1)
		c.expect(1)
		r.sql(r, `insert into rl_trig values (1,'one'); update rl_trig set name='two'; delete from rl_trig;`)
		a.expect(3)
		b.expect(3)
		r.sql(r, `select realtime.send('{"p":1}', 'pub', 'rl_all_trig', false); select realtime.send('[1,"x"]', 'arr', 'rl_all_trig'); begin; select realtime.send('{}', 'rolled', 'rl_all_trig'); rollback;`)
		c.expect(1)
		a.expect(1)
		b.expect(1)
		a.quiet(quiet)
		c.quiet(quiet)
	})
	compare(t, "replay", func(r *run) {
		tok := userToken(alice, time.Hour)
		r.sql(r, `delete from realtime.messages where topic = 'rl_all_replay'`)
		for i := range 4 {
			r.sql(r, fmt.Sprintf(`select realtime.send('{"n":%d}', 'ev', 'rl_all_replay')`, i))
		}
		for i, cfg := range []string{`{"limit":2}`, `{"since":0,"limit":3}`, `{"since":"x"}`, `{"limit":0}`, `{"since":99999999999999}`, `{}`} {
			for _, v := range []string{"1.0.0", "2.0.0"} {
				a := r.dial(fmt.Sprint("a", i, v[:1]), v)
				a.send("1", "1", "realtime:rl_all_replay", "phx_join", `{"config":{"private":true,"broadcast":{"replay":`+cfg+`}},"access_token":"`+tok+`"}`)
				a.collect(5, time.Second, false)
				a.close()
			}
		}
	})
	compare(t, "persist", func(r *run) {
		tok := userToken(alice, time.Hour)
		a, b := r.dial("a", "2.0.0"), r.dial("b", "2.0.0")
		join := `{"config":{"private":true,"broadcast":{"ack":true}},"access_token":"` + tok + `"}`
		a.send("1", "1", "realtime:rl_all_persist", "phx_join", join)
		b.send("1", "1", "realtime:rl_all_persist", "phx_join", join)
		a.expect(1)
		b.expect(1)
		a.binary("1", "2", "rl_all_persist", "e", `{"persist":true}`, 1, `{"a":1}`)
		a.expect(1)
		b.expect(1)
		a.binary("1", "3", "rl_all_persist", "e", `{"persist":{"ttl":-1}}`, 1, `{"a":1}`)
		a.expect(1)
		a.quiet(quiet)
		b.quiet(quiet)
	})
}

func TestPresence(t *testing.T) {
	versions(t, "basics", func(r *run, vsn string) {
		a, b := r.dial("a", vsn), r.dial("b", vsn)
		cfg := func(k string) string { return `{"presence":{"key":"` + k + `","enabled":true}}` }
		topic := "realtime:rl_pp" + vsn
		a.join("1", "rl_pp"+vsn, cfg("ka"))
		a.expect(2)
		b.join("1", "rl_pp"+vsn, cfg("kb"))
		b.expect(2)
		a.send("1", "2", topic, "presence", `{"type":"presence","event":"track","payload":{"n":1}}`)
		a.expectAny(2)
		b.expect(1)
		a.send("1", "3", topic, "presence", `{"type":"presence","event":"TRACK","payload":{"n":1}}`)
		a.expect(1)
		a.send("1", "4", topic, "presence", `{"type":"presence","event":"track","payload":{"n":2}}`)
		a.expectAny(2)
		b.expect(1)
		b.send("1", "2", topic, "presence", `{"type":"presence","event":"track","payload":{"m":1}}`)
		b.expectAny(2)
		a.expect(1)
		c := r.dial("c", vsn)
		c.join("1", "rl_pp"+vsn, cfg("ka"))
		c.expect(2)
		c.send("1", "2", topic, "presence", `{"type":"presence","event":"track","payload":{"n":3}}`)
		c.expectAny(2)
		a.expect(1)
		b.expect(1)
		a.send("1", "5", topic, "presence", `{"type":"presence","event":"untrack"}`)
		a.expectAny(2)
		b.expect(1)
		c.expect(1)
		b.close()
		a.expect(1)
		c.expect(1)
		c.send("1", "9", topic, "phx_leave", `{}`)
		c.expect(2)
		a.expect(1)
		a.quiet(quiet)
	})
	compare(t, "errors", func(r *run) {
		a := r.dial("a", "2.0.0")
		a.join("1", "rl_pe", `{"presence":{"key":"k","enabled":false}}`)
		a.expect(1)
		for i, p := range []string{`{}`, `{"event":"untrack"}`, `{"event":"what"}`, `{"event":"track","payload":"text"}`, `{"event":"track"}`} {
			a.send("1", fmt.Sprint(i+2), "realtime:rl_pe", "presence", p)
			a.collect(3, 700*time.Millisecond, true)
		}
	})
	compare(t, "enable_by_track", func(r *run) {
		a := r.dial("a", "2.0.0")
		a.join("1", "rl_pt", `{"presence":{"key":"k"}}`)
		a.expect(1)
		a.send("1", "2", "realtime:rl_pt", "presence", `{"event":"track","payload":{"a":1}}`)
		a.expectAny(3)
		a.quiet(quiet)
	})
	compare(t, "disabled_listener", func(r *run) {
		a, b, c := r.dial("a", "2.0.0"), r.dial("b", "2.0.0"), r.dial("c", "2.0.0")
		a.join("1", "rl_pd", `{"presence":{"key":"k","enabled":true}}`)
		b.join("1", "rl_pd", `{}`)
		c.join("1", "rl_pd", `{"presence":{"key":"c","enabled":false}}`)
		a.expect(2)
		b.expect(1)
		c.expect(1)
		a.send("1", "2", "realtime:rl_pd", "presence", `{"event":"track","payload":{"a":1}}`)
		a.expectAny(2)
		b.quiet(quiet)
		c.quiet(quiet)
	})
	compare(t, "rate_limit", func(r *run) {
		a := r.dial("a", "2.0.0")
		a.join("1", "rl_pr1", `{"presence":{"key":"k","enabled":true}}`)
		a.expect(2)
		for i := range 7 {
			a.send("1", fmt.Sprint(i+2), "realtime:rl_pr1", "presence", fmt.Sprintf(`{"event":"track","payload":{"a":%d}}`, i))
			a.collect(3, 300*time.Millisecond, true)
		}
	})
}

func TestPrivate(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	for i, c := range []struct{ topic, token string }{
		{"rl_all_1", userToken(alice, time.Hour)},
		{"rl_none", userToken(alice, time.Hour)},
		{"rl_alice", userToken(alice, time.Hour)},
		{"rl_alice", userToken(bob, time.Hour)},
		{"rl_all_1", dotenv["ANON_KEY"]},
		{"rl_all_1", userToken(alice, -time.Hour)},
		{"rl_all_1", "nope"},
		{"rl_all_1", "a.b.c"},
		{"rl_all_1", userToken(alice, time.Hour) + "x"},
		{"rl_all_1", token(map[string]any{"role": "authenticated"})},
		{"rl_all_1", token(map[string]any{"exp": exp})},
		{"rl_all_1", token(map[string]any{"role": "authenticated", "exp": "soon"})},
		{"rl_all_1", token(map[string]any{"role": "nobody", "exp": exp})},
		{"rl_pr_1", userToken(alice, time.Hour)},
		{"rl_all_1", "sb_publishable_x"},
		{"rl_all_1", "eyJhbGciOiJub25lIn0.e30."},
		{"rl_all_1", "eyJhbGciOiJFUzI1NiIsImtpZCI6Im5vcGUiLCJ0eXAiOiJKV1QifQ.e30.AAAA"},
	} {
		for _, private := range []string{"true", "false"} {
			compare(t, fmt.Sprint("join", i, "_private_", private), func(r *run) {
				a := r.dial("a", "2.0.0")
				a.send("1", "1", "realtime:"+c.topic, "phx_join", `{"config":{"private":`+private+`,"presence":{"key":"k","enabled":true}},"access_token":"`+c.token+`"}`)
				a.collect(2, 5500*time.Millisecond, false)
			})
		}
	}
	compare(t, "write", func(r *run) {
		tok := userToken(alice, time.Hour)
		for i, topic := range []string{"rl_ro_1", "rl_bc_1", "rl_all_w"} {
			a, b := r.dial(fmt.Sprint("a", i), "2.0.0"), r.dial(fmt.Sprint("b", i), "2.0.0")
			join := `{"config":{"private":true,"broadcast":{"ack":true},"presence":{"key":"k","enabled":true}},"access_token":"` + tok + `"}`
			a.send("1", "1", "realtime:"+topic, "phx_join", join)
			a.collect(2, time.Second, false)
			b.send("1", "1", "realtime:"+topic, "phx_join", join)
			b.collect(2, time.Second, false)
			a.send("1", "2", "realtime:"+topic, "broadcast", broadcast("x", `{"a":1}`))
			a.binary("1", "3", topic, "bin", "", 1, `{"a":1}`)
			a.collect(2, time.Second, false)
			b.collect(2, time.Second, false)
			a.send("1", "4", "realtime:"+topic, "presence", `{"event":"track","payload":{"a":1}}`)
			a.collect(2, time.Second, true)
			b.collect(1, time.Second, false)
		}
	})
	compare(t, "public_private", func(r *run) {
		tok := userToken(alice, time.Hour)
		a, b := r.dial("a", "2.0.0"), r.dial("b", "2.0.0")
		a.send("1", "1", "realtime:rl_all_pp", "phx_join", `{"config":{"private":true},"access_token":"`+tok+`"}`)
		b.join("1", "rl_all_pp", `{}`)
		a.expect(1)
		b.expect(1)
		a.send("1", "2", "realtime:rl_all_pp", "broadcast", broadcast("x", `{}`))
		b.send("1", "2", "realtime:rl_all_pp", "broadcast", broadcast("x", `{}`))
		a.quiet(quiet)
		b.quiet(quiet)
	})
	compare(t, "access_token", func(r *run) {
		a := r.dial("a", "2.0.0")
		a.send("1", "1", "realtime:rl_alice_t", "phx_join", `{"config":{"private":true},"access_token":"`+userToken(alice, time.Hour)+`"}`)
		a.expect(1)
		a.send("1", "2", "realtime:rl_alice_t", "access_token", `{"access_token":null}`)
		a.send("1", "3", "realtime:rl_alice_t", "access_token", `{"access_token":"`+userToken(bob, time.Hour)+`"}`)
		a.expect(2)
		for i, tok := range []string{"nope", userToken(alice, -time.Hour), userToken(alice, time.Hour) + "x"} {
			b := r.dial(fmt.Sprint("b", i), "1.0.0")
			b.join("1", "rl_tok", `{}`)
			b.expect(1)
			b.send("1", "2", "realtime:rl_tok", "access_token", `{"access_token":"`+tok+`"}`)
			b.expect(2)
		}
	})
	compare(t, "expiry", func(r *run) {
		a := r.dial("a", "2.0.0")
		a.send("1", "1", "realtime:rl_exp", "phx_join", `{"config":{},"access_token":"`+userToken(alice, 3*time.Second)+`"}`)
		a.expect(3)
		a.quiet(quiet)
	})
}

// warmUp waits until changes arrive: the official server loses those of the
// first seconds after its first subscription. Both servers subscribe again,
// at some time within a minute, when the tables of the publication changed.
func warmUp(t *testing.T) {
	compareAlone(t, "warm_up", func(r *run) {
		a := r.dial("a", "2.0.0")
		a.join("1", "rl_warm", `{"postgres_changes":[{"event":"DELETE","schema":"public","table":"rl_wide"}]}`)
		a.expect(2)
		for range 60 {
			r.sql(r, `insert into rl_wide values (99); delete from rl_wide where id = 99;`)
			select {
			case <-a.frames:
				time.Sleep(time.Until(setupDone.Add(70 * time.Second)))
				return
			case <-time.After(time.Second):
			}
		}
		r.Errorf("%s: no changes", r.target.name)
	})
}

func TestPostgresChanges(t *testing.T) {
	warmUp(t)
	compareAlone(t, "events", func(r *run) {
		a, b := r.dial("a", "2.0.0"), r.dial("b", "1.0.0")
		a.join("1", "rl_c1", `{"postgres_changes":[{"event":"*","schema":"public","table":"rl_items"},{"event":"INSERT","schema":"public","table":"rl_items","filter":"id=eq.2"}]}`)
		b.join("1", "rl_c2", `{"postgres_changes":[{"event":"DELETE","schema":"public","table":"rl_items"},{"event":"update","schema":"public","table":"rl_wide"}]}`)
		a.expect(2)
		b.expect(2)
		time.Sleep(time.Second)
		r.sql(r, `insert into rl_items values (1,'one',1,'{a,b}','{"k":[1,2]}'),(2,'two',null,null,null); update rl_items set qty = 5 where id = 1; delete from rl_items where id < 3;
			insert into rl_wide values (1); update rl_wide set a = true, b = 12.50, c = '2024-01-02 03:04:05.678+00', d = '2024-01-02', e = '`+alice+`', f = 1.5, g = '\x01ff', h = 9007199254740993, big = repeat('x', 100), "Qüoted" = 'ğ' where id = 1; delete from rl_wide;`)
		a.expect(5)
		b.expect(3)
		a.quiet(time.Second)
		b.quiet(quiet)
	})
	compareAlone(t, "rls", func(r *run) {
		cfg := `{"config":{"postgres_changes":[{"event":"*","schema":"public","table":"rl_secret"}]},"access_token":"`
		a, b, s, n := r.dial("alice", "2.0.0"), r.dial("bob", "2.0.0"), r.dial("service", "2.0.0", "apikey", dotenv["SERVICE_ROLE_KEY"]), r.dial("anon", "2.0.0")
		a.send("1", "1", "realtime:rl_r", "phx_join", cfg+userToken(alice, time.Hour)+`"}`)
		b.send("1", "1", "realtime:rl_r", "phx_join", cfg+userToken(bob, time.Hour)+`"}`)
		s.send("1", "1", "realtime:rl_r", "phx_join", cfg+dotenv["SERVICE_ROLE_KEY"]+`"}`)
		n.join("1", "rl_r", `{"postgres_changes":[{"event":"*","schema":"public","table":"rl_secret"}]}`)
		for _, c := range []*client{a, b, s, n} {
			c.expect(2)
		}
		time.Sleep(time.Second)
		r.sql(r, `insert into rl_secret values (1,'`+alice+`','a'),(2,'`+bob+`','b'); update rl_secret set note='c' where id = 2; delete from rl_secret where id = 1;`)
		s.expect(4)
		a.expect(2)
		b.expect(3)
		n.expect(1)
		for _, c := range []*client{a, b, s, n} {
			c.quiet(quiet)
		}
	})
	compareAlone(t, "filters", func(r *run) {
		cs := []*client{}
		for i, f := range []string{"id=eq.12", "id=neq.12", "id=lt.12", "id=gte.12", "name=in.(n11,n13)", "name=eq.n12", "qty=gt.1", "id=not.eq.12", "name=like.n1%", "name=is.null"} {
			c := r.dial(fmt.Sprint("f", i), "2.0.0")
			c.join("1", fmt.Sprint("rl_f", i), `{"postgres_changes":[{"event":"INSERT","schema":"public","table":"rl_items","filter":"`+f+`"}]}`)
			cs = append(cs, c)
		}
		for _, c := range cs {
			c.expect(2)
		}
		time.Sleep(time.Second)
		r.sql(r, `insert into rl_items values (11,'n11',1),(12,'n12',2),(13,null,3); delete from rl_items where id > 10;`)
		time.Sleep(2 * time.Second)
		for _, c := range cs {
			c.quiet(quiet)
		}
	})
	compareAlone(t, "bad_params", func(r *run) {
		var cs []*client
		for i, p := range []string{
			`{"event":"*","schema":"public","table":"rl_nope"}`,
			`{"event":"*","schema":"public","table":"rl_items","filter":"id=xx.1"}`,
			`{"event":"*","schema":"public","table":"rl_items","filter":"nope"}`,
			`{"event":"*","schema":"public","table":"rl_items","filter":"nocol=eq.1"}`,
			`{"event":"*","schema":"public","table":"rl_items","filter":"id=eq.abc"}`,
			`{"event":"*","schema":"public","table":"rl_items","filter":""}`,
			`{"event":"*","schema":"public"}`,
			`{"event":"*","schema":"nope"}`,
			`{"event":"*","schema":"*"}`,
			`{"event":"*"}`,
			`{"event":"WHAT","schema":"public","table":"rl_items"}`,
			`{"schema":"public","table":"rl_items"}`,
			`{"event":"*","schema":"public","table":"rl_trig"}`,
			`{"table":"rl_items"}`,
			`{"event":"INSERT","schema":"public","table":"rl_items","select":["id"]}`,
			`{"event":"INSERT","schema":"public","table":"rl_items","select":["id"],"filter":"id=eq.1"}`,
			`{"event":"INSERT","schema":"public","table":"rl_items","select":["nocol"]}`,
			`{"event":5,"schema":"public","table":"rl_items","extra":true}`,
			`{"event":"INSERT","schema":"public","table":"rl_items","filter":"id=in.(1,2"}`,
		} {
			c := r.dial(fmt.Sprint("p", i), "2.0.0")
			c.join("1", fmt.Sprint("rl_bad", i), `{"postgres_changes":[`+p+`]}`)
			cs = append(cs, c)
		}
		for _, c := range cs {
			c.collect(2, 6*time.Second, false)
		}
	})
	compareAlone(t, "old_api", func(r *run) {
		a := r.dial("a", "1.0.0")
		a.send("1", "1", "realtime:public:rl_items:id=eq.21", "phx_join", `{}`)
		a.expect(2)
		time.Sleep(time.Second)
		r.sql(r, `insert into rl_items values (20,'x'),(21,'y'); delete from rl_items where id in (20,21);`)
		a.expect(2)
		a.quiet(quiet)
	})
	compareAlone(t, "refresh", func(r *run) {
		a := r.dial("a", "2.0.0")
		a.send("1", "1", "realtime:rl_ref1", "phx_join", `{"config":{"postgres_changes":[{"event":"INSERT","schema":"public","table":"rl_secret"}]},"access_token":"`+userToken(bob, time.Hour)+`"}`)
		a.expect(2)
		a.send("1", "2", "realtime:rl_ref1", "access_token", `{"access_token":"`+userToken(alice, time.Hour)+`"}`)
		a.expect(1)
		time.Sleep(time.Second)
		r.sql(r, `insert into rl_secret values (31,'`+alice+`','a'),(32,'`+bob+`','b');`)
		a.expect(1)
		a.quiet(quiet)
	})
}
