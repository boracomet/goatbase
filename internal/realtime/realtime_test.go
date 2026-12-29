package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	gojwt "github.com/golang-jwt/jwt/v5"

	"goatbase/internal/jwt"
)

const secret = "a-test-secret-with-enough-characters"

func sign(claims gojwt.MapClaims) string {
	s, _ := gojwt.NewWithClaims(gojwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	return s
}

func anon() string {
	return sign(gojwt.MapClaims{"role": "anon", "exp": time.Now().Add(time.Hour).Unix()})
}

// testServer has no database, which public channels do not need.
func testServer(t *testing.T) (*server, string) {
	v, err := jwt.New(secret, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &server{ctx: ctx, jwt: v, lim: loadLimits(), log: slog.New(slog.DiscardHandler), hub: newHub()}
	s.lim.channelBackoff, s.lim.connectBackoff = 0, 0
	s.cdc, s.stream = newCDC(s), newStream(s)
	s.stream.running, s.stream.isReady = true, true
	ts := httptest.NewServer(http.HandlerFunc(s.serveWebsocket))
	t.Cleanup(func() { cancel(); ts.Close() })
	return s, strings.Replace(ts.URL, "http", "ws", 1) + "/?vsn=2.0.0&apikey=" + anon()
}

func dial(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.Dial(t.Context(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(-1)
	t.Cleanup(func() { ws.CloseNow() })
	return ws
}

func write(t *testing.T, ws *websocket.Conn, s string) {
	t.Helper()
	if err := ws.Write(t.Context(), websocket.MessageText, []byte(s)); err != nil {
		t.Fatal(err)
	}
}

func readFrame(t *testing.T, ws *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, b, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timeout: " + what)
}

func TestVerify(t *testing.T) {
	v, _ := jwt.New(secret, "")
	s := &server{jwt: v}
	now := time.Now().Unix()
	for _, c := range []struct{ token, want string }{
		{anon(), ""},
		{"nope", errMalformed.Error()},
		{"a.b.c", errMalformed.Error()},
		{anon() + "x", errSignature.Error()},
		{"eyJhbGciOiJub25lIn0.e30.", errSigner.Error()},
		{sign(gojwt.MapClaims{"role": "anon"}), errClaims.Error()},
		{sign(gojwt.MapClaims{"exp": now + 60}), errClaims.Error()},
		{sign(gojwt.MapClaims{"role": "anon", "exp": now - 10}), "InvalidJWTToken: Token has expired 10 seconds ago"},
		{sign(gojwt.MapClaims{"role": "anon", "exp": now - 100}), "InvalidJWTToken: Token has expired 100 seconds ago"},
		{sign(gojwt.MapClaims{"role": "anon", "exp": "soon"}), errInvalidClaim("exp").Error()},
		{sign(gojwt.MapClaims{"role": "anon", "exp": now + 60, "iat": "x"}), errInvalidClaim("iat").Error()},
	} {
		got := ""
		if _, err := s.verify(c.token); err != nil {
			got = err.Error()
		}
		if got != c.want && !(strings.HasPrefix(c.want, "InvalidJWTToken: Token has") && strings.HasPrefix(got, "InvalidJWTToken: Token has")) {
			t.Errorf("%s: got %q, want %q", c.token, got, c.want)
		}
	}
}

func TestBindingParams(t *testing.T) {
	for _, c := range []struct{ params, want string }{
		{`{"schema":"public","table":"m","filter":"subject=eq.hey"}`, `event: *, schema: public, table: m, filters: [{"subject", "eq", "hey", false}], select: nil`},
		{`{"schema":"public","table":"m","filter":"subject=in.(hidee,ho)"}`, `event: *, schema: public, table: m, filters: [{"subject", "in", "{hidee,ho}", false}], select: nil`},
		{`{"schema":"public","table":"m","filter":"subject=not.like.hey%"}`, `event: *, schema: public, table: m, filters: [{"subject", "like", "hey%", true}], select: nil`},
		{`{"schema":"public","table":"m","filter":"id=gt.0,id=lt.100"}`, `event: *, schema: public, table: m, filters: [{"id", "gt", "0", false}, {"id", "lt", "100", false}], select: nil`},
		{`{"schema":"public","table":"m","filter":"a=eq.\"x,y\",b=in.(\"1,2\",3)"}`, `event: *, schema: public, table: m, filters: [{"a", "eq", "x,y", false}, {"b", "in", "{\"1,2\",3}", false}], select: nil`},
		{`{"schema":"public","table":"m","filter":"  "}`, `event: *, schema: public, table: m, filters: [], select: nil`},
		{`{"schema":"public"}`, `event: *, schema: public, table: *, filters: [], select: nil`},
		{`{"event":"insert","table":"m"}`, `event: INSERT, schema: public, table: m, filters: [], select: nil`},
		{`{"table":"m","select":["a"]}`, `event: *, schema: public, table: m, filters: [], select: ["a"]`},
		{`{"schema":"public","table":"m","filter":"subject=foo.hey"}`, "Error parsing `filter` params: [\"foo\", \"hey\"]"},
		{`{"schema":"public","table":"m","filter":"undefined"}`, "Error parsing `filter` params: [\"undefined\"]"},
		{`{"schema":"public","table":"m","filter":"a=eq.1,"}`, "Error parsing `filter` params: filter must not contain empty segments (check for extra commas)"},
		{`{}`, "No subscription params provided. Please provide at least a `schema` or `table` to subscribe to: %{}"},
		{`{"schema":"*","select":["a"]}`, "Column selection is not supported for wildcard subscriptions. Provide an explicit schema and table name."},
	} {
		var b binding
		b.parse(decodeAny([]byte(c.params)).(map[string]any))
		got := b.describe()
		if b.err != nil {
			got = b.err.msg
		}
		if got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.params, got, c.want)
		}
	}
}

func TestBinaryFrames(t *testing.T) {
	in := "\x03\x01\x01\x0a\x02\x00\x01" + "1" + "2" + "realtime:a" + "ev" + `{"x":1}`
	m, ok := decode(true, websocket.MessageBinary, []byte(in))
	want := message{joinRef: json.RawMessage(`"1"`), ref: json.RawMessage(`"2"`), topic: "realtime:a", event: "broadcast",
		user: &userBroadcast{event: "ev", meta: []byte{}, isJSON: true, payload: []byte(`{"x":1}`)}}
	if !ok || !reflect.DeepEqual(m, want) {
		t.Fatalf("%v %+v", ok, m)
	}
	for i := range in[:len(in)-len(`{"x":1}`)] {
		if _, ok := decode(true, websocket.MessageBinary, []byte(in[:i])); ok {
			t.Errorf("accepted only %d bytes", i)
		}
	}
	if got := string(m.user.frame(true, m.topic).data); got != "\x04\x0a\x02\x00\x01realtime:aev"+`{"x":1}` {
		t.Errorf("%q", got)
	}
	bin := &userBroadcast{event: "ev", payload: []byte{1}}
	if bin.frame(false, "t").data != nil {
		t.Error("V1 cannot carry binary payloads")
	}
}

func TestInsertMessage(t *testing.T) {
	s, url := testServer(t)
	ws := dial(t, url)
	write(t, ws, `["1","1","realtime:t","phx_join",{"config":{}}]`)
	readFrame(t, ws)
	rel := "R\x00\x00\x00\x07realtime\x00messages\x00d\x00\x05"
	for _, c := range []string{"topic", "event", "payload", "private", "id"} {
		rel += "\x00" + c + "\x00\x00\x00\x00\x19\xff\xff\xff\xff"
	}
	ins := "I\x00\x00\x00\x07N\x00\x05"
	for _, v := range []string{"t", "ev", `{"a":1}`, "f", "x"} {
		ins += "t\x00\x00\x00" + string(rune(len(v))) + v
	}
	relations := map[uint32][]string{}
	for _, m := range []string{rel, ins} {
		if err := s.stream.change(relations, []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	if got := readFrame(t, ws); got != "\x04\x0a\x02\x0a\x01realtime:tev"+`{"id":"x"}{"a":1}` {
		t.Errorf("%q", got)
	}
	for i := 1; i < len(ins); i++ {
		if s.stream.change(relations, []byte(ins[:i])) == nil {
			t.Errorf("accepted %d bytes", i)
		}
	}
}

func TestSlowClient(t *testing.T) {
	s, url := testServer(t)
	s.lim.queueBytes = 4 << 20
	slow, fast := dial(t, url), dial(t, url)
	for _, ws := range []*websocket.Conn{slow, fast} {
		write(t, ws, `["1","1","realtime:t","phx_join",{"config":{}}]`)
		readFrame(t, ws)
	}
	payload := []byte(`"` + strings.Repeat("x", 1<<20) + `"`)
	started := time.Now()
	for range 40 {
		s.hub.publish(topicKey{"t", false}, broadcast{json: payload}, nil)
		if len(readFrame(t, fast)) < 1<<20 {
			t.Fatal("short frame")
		}
	}
	if d := time.Since(started); d > 10*time.Second {
		t.Errorf("the slow client held the others up for %s", d)
	}
	eventually(t, "disconnect of the slow client", func() bool { return s.sockets.Load() == 1 })
	write(t, fast, `[null,"2","phoenix","heartbeat",{}]`)
	readFrame(t, fast)
}

func TestTimeouts(t *testing.T) {
	s, url := testServer(t)
	s.lim.idle = 200 * time.Millisecond
	ws := dial(t, url)
	_, _, err := ws.Read(t.Context())
	if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Errorf("idle: %v", err)
	}
	s.lim.idle, s.lim.noChannel = time.Minute, 200*time.Millisecond
	ws = dial(t, url)
	_, _, err = ws.Read(t.Context())
	if websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Errorf("no channels: %v", err)
	}
	eventually(t, "sockets", func() bool { return s.sockets.Load() == 0 })
}

func TestMaxUsers(t *testing.T) {
	s, url := testServer(t)
	s.lim.maxUsers = 1
	dial(t, url)
	_, res, err := websocket.Dial(t.Context(), url, nil)
	if err == nil || res.StatusCode != http.StatusTooManyRequests {
		t.Errorf("%v", err)
	}
}

// TestChurn is for the race detector: clients join, track, send and leave the
// same topics at once, and nothing may remain.
func TestChurn(t *testing.T) {
	s, url := testServer(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			for round := range 5 {
				ws, _, err := websocket.Dial(context.Background(), url, nil)
				if err != nil {
					t.Error(err)
					return
				}
				go func() {
					for {
						if _, _, err := ws.Read(context.Background()); err != nil {
							return
						}
					}
				}()
				for n := range 10 {
					topic := fmt.Sprint("realtime:t", n%3)
					for _, m := range []string{
						`["%d","1","%s","phx_join",{"config":{"broadcast":{"self":true,"ack":true},"presence":{"enabled":true,"key":"k"}}}]`,
						`["%d","2","%s","presence",{"event":"track","payload":{"a":1}}]`,
						`["%d","3","%s","broadcast",{"event":"x","payload":{}}]`,
						`["%d","4","%s","access_token",{"access_token":"` + sign(gojwt.MapClaims{"role": "anon", "exp": time.Now().Unix() + 60 + int64(n)}) + `"}]`,
						`["%d","5","%s","phx_leave",{}]`,
					} {
						if n%2 == 0 && strings.Contains(m, "phx_leave") {
							continue
						}
						ws.Write(context.Background(), websocket.MessageText, fmt.Appendf(nil, m, n, topic))
					}
				}
				if (i+round)%2 == 0 {
					ws.CloseNow()
				} else {
					ws.Close(websocket.StatusNormalClosure, "")
				}
			}
		})
	}
	wg.Wait()
	eventually(t, "all sockets and topics are gone", func() bool {
		s.hub.mu.RLock()
		defer s.hub.mu.RUnlock()
		s.stream.mu.Lock()
		defer s.stream.mu.Unlock()
		return s.sockets.Load() == 0 && len(s.hub.topics) == 0 && s.stream.users == 0
	})
}
