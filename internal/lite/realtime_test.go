package lite

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	gojwt "github.com/golang-jwt/jwt/v5"
)

// phoenix is a client of the channel protocol.
type phoenix struct {
	f  *fixture
	ws *websocket.Conn
	in chan map[string]any
	n  int
}

func (f *fixture) phoenix() *phoenix {
	f.Helper()
	ws, _, err := websocket.Dial(f.Context(), "ws"+strings.TrimPrefix(f.url, "http")+"/realtime/v1/websocket?vsn=1.0.0&apikey="+f.anon, nil)
	if err != nil {
		f.Fatal(err)
	}
	p := &phoenix{f: f, ws: ws, in: make(chan map[string]any, 1000)}
	f.Cleanup(func() { ws.CloseNow() })
	go func() {
		for {
			_, b, err := ws.Read(context.Background())
			if err != nil {
				close(p.in)
				return
			}
			var m map[string]any
			json.Unmarshal(b, &m)
			p.in <- m
		}
	}()
	return p
}

func (p *phoenix) send(topic, event string, payload any) {
	p.f.Helper()
	p.n++
	b, _ := json.Marshal(map[string]any{"topic": "realtime:" + topic, "event": event, "payload": payload, "ref": fmt.Sprint(p.n), "join_ref": "1"})
	if err := p.ws.Write(p.f.Context(), websocket.MessageText, b); err != nil {
		p.f.Fatal(err)
	}
}

// next returns the next message with one of the events, or nil in time.
func (p *phoenix) next(wait time.Duration, events ...string) map[string]any {
	end := time.After(wait)
	for {
		select {
		case m, ok := <-p.in:
			if !ok {
				return nil
			}
			for _, e := range events {
				if m["event"] == e {
					return m["payload"].(map[string]any)
				}
			}
		case <-end:
			return nil
		}
	}
}

// join returns the status and the reason.
func (p *phoenix) join(topic, token string, config map[string]any) (string, string) {
	p.f.Helper()
	p.send(topic, "phx_join", map[string]any{"config": config, "access_token": token})
	r := p.next(5*time.Second, "phx_reply")
	if r == nil {
		p.f.Fatal("no reply to a join")
	}
	reason, _ := r["response"].(map[string]any)["reason"].(string)
	return r["status"].(string), reason
}

// listen joins with postgres_changes and returns the system message.
func (p *phoenix) listen(topic, token string, changes ...map[string]any) string {
	p.f.Helper()
	if st, why := p.join(topic, token, map[string]any{"postgres_changes": changes}); st != "ok" {
		p.f.Fatalf("join: %s", why)
	}
	m := p.next(5*time.Second, "system")
	if m == nil {
		p.f.Fatal("no system message")
	}
	return fmt.Sprint(m["status"], ": ", m["message"])
}

func (p *phoenix) changes(n int) (out []string) {
	for {
		wait := 5 * time.Second
		if len(out) >= n {
			wait = 150 * time.Millisecond // nothing else may follow
		}
		m := p.next(wait, "postgres_changes")
		if m == nil {
			return
		}
		d := m["data"].(map[string]any)
		rec, _ := json.Marshal(d["record"])
		old, _ := json.Marshal(d["old_record"])
		out = append(out, fmt.Sprintf("%s %s %s %s", d["table"], d["type"], rec, old))
	}
}

func (f *fixture) same(what string, got []string, want ...string) {
	f.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		f.Errorf("%s: got\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRealtimeChanges(t *testing.T) {
	f := start(t, "CHANNEL_ERROR_BACKOFF_MS", "1")
	a, b := f.account("ann@example.com"), f.account("bob@example.com")
	f.exec(`
create table notes (id integer primary key, owner uuid not null default (auth.uid()), done boolean default false, meta jsonb, n numeric);
alter table notes enable row level security;
create policy own on notes for all to authenticated using (owner = (select auth.uid()));
create table closed (id integer primary key, secret text);
create table keyless (v text);
grant select on keyless to anon;`)
	all := map[string]any{"event": "*", "schema": "public", "table": "notes"}
	ann, bob, anon, svc, wild, some := f.phoenix(), f.phoenix(), f.phoenix(), f.phoenix(), f.phoenix(), f.phoenix()
	ok := "ok: Subscribed to PostgreSQL"
	for i, got := range []string{ann.listen("x", a.token, all), bob.listen("x", b.token, all), anon.listen("x", f.anon, all, map[string]any{"event": "*", "schema": "public", "table": "closed"}),
		svc.listen("x", f.svc, all), wild.listen("x", b.token, map[string]any{"event": "*", "schema": "*"}),
		some.listen("x", a.token, map[string]any{"event": "UPDATE", "schema": "public", "table": "notes", "filter": "id=in.(1,2),done=is.true", "select": []string{"done"}})} {
		if got != ok {
			t.Errorf("%d: %s", i, got)
		}
	}
	f.want("insert", f.do("POST", "/rest/v1/notes", a.token, `{"id":1,"meta":{"k":[1]},"n":1.5}`), 201, "")
	f.want("update", f.do("PATCH", "/rest/v1/notes?id=eq.1", a.token, `{"done":true}`), 204, "")
	f.exec(`insert into notes (id, owner) values (2, '` + b.id + `'); insert into closed values (1, 'x'); update notes set owner = '` + b.id + `' where id = 1`)
	if err := f.s.Exec(t.Context(), `insert into notes (id) values (9); insert into notes (id) values (9)`); err == nil {
		t.Error("a script with a conflict succeeds")
	}
	if r := f.do("POST", "/rest/v1/notes", a.token, `[{"id":3},{"id":1}]`); r.code != 409 {
		t.Errorf("conflict: %d %s", r.code, r.body)
	}
	f.want("delete", f.do("DELETE", "/rest/v1/notes?id=eq.2", b.token, nil), 204, "")

	one := `notes INSERT {"done":false,"id":1,"meta":{"k":[1]},"n":1.5,"owner":"` + a.id + `"} null`
	two := `notes UPDATE {"done":true,"id":1,"meta":{"k":[1]},"n":1.5,"owner":"` + a.id + `"} {"id":1}`
	three := `notes INSERT {"done":false,"id":2,"meta":null,"n":null,"owner":"` + b.id + `"} null`
	four := `notes UPDATE {"done":true,"id":1,"meta":{"k":[1]},"n":1.5,"owner":"` + b.id + `"} {"id":1}`
	five := `notes DELETE null {"id":2}`
	f.same("ann", ann.changes(2), one, two)
	f.same("bob", bob.changes(3), three, four, five)
	f.same("service", svc.changes(5), one, two, three, four, five)
	f.same("wildcard", wild.changes(3), three, four, five)
	f.same("filtered", some.changes(1), `notes UPDATE {"done":true,"id":1} {"id":1}`)
	f.same("anon", anon.changes(0))

	f.exec(`insert into keyless values ('a')`)
	open := f.phoenix()
	open.listen("x", f.anon, map[string]any{"event": "INSERT", "schema": "public", "table": "keyless"})
	f.exec(`insert into keyless values ('b')`)
	f.same("granted", open.changes(1), `keyless INSERT {"v":"b"} null`)
	f.exec(`revoke select on keyless from anon`)
	f.exec(`insert into keyless values ('c')`)
	f.same("revoked", open.changes(0))

	for _, c := range []map[string]any{{"event": "*", "schema": "auth", "table": "users"}, {"event": "*", "schema": "public", "table": "auth.users"},
		{"event": "*", "schema": "storage", "table": "objects"}, {"event": "*", "schema": "public", "table": "goatbase.tables"}, {"event": "*", "schema": "public", "table": "nope"},
		{"event": "*", "schema": "public", "table": "notes", "filter": "nope=eq.1"}, {"event": "*", "schema": "public", "table": "notes", "filter": "id=eq.x"},
		{"event": "*", "schema": "public", "table": "notes", "filter": `id"=eq.1`}} {
		if got := f.phoenix().listen("x", f.svc, c); !strings.HasPrefix(got, "error: Unable to subscribe") {
			t.Errorf("%v: %s", c, got)
		}
	}
	// Accounts are never sent, not even to a wildcard of the service role.
	spy := f.phoenix()
	spy.listen("x", f.svc, map[string]any{"event": "*", "schema": "*", "table": "*"})
	f.account("eve@example.com")
	f.same("accounts", spy.changes(0))
}

func TestRealtimeChannels(t *testing.T) {
	f := start(t, "CHANNEL_ERROR_BACKOFF_MS", "1")
	a, b := f.account("ann@example.com"), f.account("bob@example.com")
	forged := sign(gojwt.MapClaims{"sub": a.id, "role": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}, "another-secret-of-more-than-32-characters")
	expired := sign(gojwt.MapClaims{"sub": a.id, "role": "authenticated", "exp": time.Now().Add(-time.Hour).Unix()}, secret)
	for tok, want := range map[string]string{forged: "JwtSignatureError", expired: "InvalidJWTToken", "x": "MalformedJWT"} {
		if st, why := f.phoenix().join("x", tok, nil); st != "error" || !strings.HasPrefix(why, want) {
			t.Errorf("join: %s %s, want %s", st, why, want)
		}
	}

	x, y := f.phoenix(), f.phoenix()
	x.join("room", a.token, map[string]any{"broadcast": map[string]any{"ack": true}, "presence": map[string]any{"key": "ann", "enabled": true}})
	y.join("room", b.token, map[string]any{"presence": map[string]any{"key": "bob", "enabled": true}})
	x.send("room", "broadcast", map[string]any{"type": "broadcast", "event": "hi", "payload": map[string]any{"n": 1}})
	if m := y.next(5*time.Second, "broadcast"); m["event"] != "hi" {
		t.Errorf("broadcast: %v", m)
	}
	x.send("room", "presence", map[string]any{"type": "presence", "event": "track", "payload": map[string]any{"at": 1}})
	if m := y.next(5*time.Second, "presence_diff"); m == nil || m["joins"].(map[string]any)["ann"] == nil {
		t.Errorf("presence: %v", m)
	}

	private := map[string]any{"private": true, "broadcast": map[string]any{"ack": true, "self": true}}
	own := "user:" + a.id
	if st, why := f.phoenix().join(own, a.token, private); st != "error" || !strings.HasPrefix(why, "Unauthorized") {
		t.Errorf("without policies: %s %s", st, why)
	}
	f.exec(`
create policy listen on realtime.messages for select to authenticated using (realtime.topic() = 'user:' || (select auth.uid())::text and extension = 'broadcast');
create policy speak on realtime.messages for insert to authenticated with check (realtime.topic() = 'user:' || (select auth.uid())::text);
create policy hear on realtime.messages for select to authenticated using (realtime.topic() = 'news');`)
	in := f.phoenix()
	if st, why := in.join(own, a.token, private); st != "ok" {
		t.Fatalf("own topic: %s", why)
	}
	if st, _ := f.phoenix().join(own, b.token, private); st != "error" {
		t.Error("bob joins ann's topic")
	}
	if st, _ := f.phoenix().join(own, f.anon, private); st != "error" {
		t.Error("anon joins ann's topic")
	}
	// The public channel of the same name is another one.
	out := f.phoenix()
	out.join(own, b.token, map[string]any{"broadcast": map[string]any{"self": true}})
	in.send(own, "broadcast", map[string]any{"type": "broadcast", "event": "mine", "payload": map[string]any{}})
	if m := in.next(5*time.Second, "broadcast"); m["event"] != "mine" {
		t.Errorf("own message: %v", m)
	}
	msg := func(topic string) string {
		return `{"messages":[{"topic":"` + topic + `","event":"http","payload":{"a":1},"private":true}]}`
	}
	if r := f.do("POST", "/realtime/v1/api/broadcast", b.token, msg(own)); r.code != 202 {
		t.Errorf("batch: %d", r.code)
	}
	if m := in.next(150*time.Millisecond, "broadcast"); m != nil {
		t.Errorf("bob writes to ann's topic: %v", m)
	}
	f.do("POST", "/realtime/v1/api/broadcast", f.svc, msg(own))
	if m := in.next(5*time.Second, "broadcast"); m == nil || m["event"] != "http" {
		t.Errorf("service role: %v", m)
	}
	if m := out.next(100*time.Millisecond, "broadcast"); m != nil {
		t.Errorf("private message in a public channel: %v", m)
	}
	news := f.phoenix()
	if st, why := news.join("news", b.token, private); st != "ok" {
		t.Fatalf("news: %s", why)
	}
	news.send("news", "broadcast", map[string]any{"type": "broadcast", "event": "fake", "payload": map[string]any{}})
	if m := news.next(5*time.Second, "phx_reply", "broadcast"); m["status"] != "error" {
		t.Errorf("write without a policy: %v", m)
	}
	if st, why := f.phoenix().join(own, a.token, map[string]any{"private": true, "broadcast": map[string]any{"replay": map[string]any{"since": 0}}}); st != "error" || !strings.Contains(why, "not supported") {
		t.Errorf("replay: %s %s", st, why)
	}
}
