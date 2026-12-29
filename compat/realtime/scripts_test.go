//go:build compat

package realtime

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const quiet = 300 * time.Millisecond

func versions(t *testing.T, name string, f func(r *run, vsn string)) {
	for _, v := range []string{"1.0.0", "2.0.0"} {
		compare(t, name+"/"+v[:1], func(r *run) { f(r, v) })
	}
}

func TestProtocol(t *testing.T) {
	versions(t, "basics", func(r *run, vsn string) {
		c := r.dial("a", vsn)
		c.send("null", "1", "phoenix", "heartbeat", "{}")
		c.expect(1)
		c.join("2", "rl_p1"+vsn, `{}`)
		c.expect(1)
		c.send("2", "3", "realtime:rl_p1"+vsn, "nonsense", `{"x":1}`)
		c.send("2", "4", "realtime:other", "broadcast", `{}`)
		c.expect(1)
		c.send("5", "5", "other:topic", "phx_join", `{}`)
		c.expect(1)
		c.send("9", "6", "realtime:rl_p1"+vsn, "phx_leave", `{}`)
		c.quiet(quiet)
		c.send("2", "7", "realtime:rl_p1"+vsn, "phx_leave", `{}`)
		c.expect(2)
		c.send("2", "8", "realtime:rl_p1"+vsn, "phx_leave", `{}`)
		c.expect(1)
		c.send("null", "9", "phoenix", "other", `{}`)
		c.quiet(quiet)
		c.send("null", "10", "phoenix", "heartbeat", "{}")
		c.expect(1)
	})
	versions(t, "duplicate_join", func(r *run, vsn string) {
		c := r.dial("a", vsn)
		c.join("1", "rl_dup"+vsn, `{"broadcast":{"self":true}}`)
		c.expect(1)
		c.join("2", "rl_dup"+vsn, `{"broadcast":{"self":true}}`)
		c.expectAny(2)
		c.send("1", "3", "realtime:rl_dup"+vsn, "broadcast", `{"type":"broadcast","event":"stale","payload":{"a":1}}`)
		c.send("2", "3", "realtime:rl_dup"+vsn, "broadcast", `{"type":"broadcast","event":"e","payload":{"a":1}}`)
		c.expect(1)
		c.quiet(quiet)
	})
	versions(t, "malformed", func(r *run, vsn string) {
		c := r.dial("a", vsn)
		c.raw(websocket.MessageText, `{"no`)
		c.raw(websocket.MessageText, `{"topic":"phoenix"}`)
		c.raw(websocket.MessageText, `["1"]`)
		c.raw(websocket.MessageText, `7`)
		c.quiet(quiet)
		c.send("null", "10", "phoenix", "heartbeat", "{}")
		c.expect(1)
		c.raw(websocket.MessageBinary, "\x09abc")
		c.quiet(quiet)
		c.send("null", "11", "phoenix", "heartbeat", "{}")
		c.expect(1)
	})
	versions(t, "empty_topic", func(r *run, vsn string) {
		c := r.dial("a", vsn)
		c.join("1", "", `{}`)
		c.expect(1)
	})
	versions(t, "ref_types", func(r *run, vsn string) {
		c := r.dial("a", vsn)
		if vsn == "2.0.0" {
			c.raw(websocket.MessageText, `[1,1,"realtime:rl_refb","phx_join",{"config":{}}]`)
			c.expect(1)
			c.raw(websocket.MessageText, `[1,2,"realtime:rl_refb","phx_leave",{}]`)
		} else {
			c.raw(websocket.MessageText, `{"topic":"realtime:rl_refa","event":"phx_join","payload":{"config":{}},"ref":1}`)
			c.expect(1)
			c.raw(websocket.MessageText, `{"topic":"realtime:rl_refa","event":"phx_leave","payload":{},"ref":2}`)
		}
		c.expect(2)
		c.quiet(quiet)
	})
	compare(t, "connect_errors", func(r *run) {
		for _, k := range []string{"x", userToken(alice, time.Hour)} {
			if c := r.dial("a", "1.0.0", "apikey", k); c != nil {
				r.logf("connected")
			}
		}
		for _, v := range []string{"3.0.0", ""} {
			if c := r.dial("a", v); c != nil {
				r.logf("connected")
			}
		}
		r.http("GET", "/websocket?vsn=1.0.0", "", "", "")
		r.http("GET", "/api/ping", "", "", "")
		r.http("GET", "/nope", "", "", "")
		r.http("GET", "/api/broadcast", "", "", "")
	})
	versions(t, "same_topic_twice", func(r *run, vsn string) {
		a, b := r.dial("a", vsn), r.dial("b", vsn)
		a.send("null", "1", "realtime:rl_nojr"+vsn, "phx_join", `{"config":{}}`)
		a.expect(1)
		a.send("7", "2", "realtime:rl_nojr"+vsn, "broadcast", `{"event":"x","payload":{}}`)
		a.send("null", "3", "realtime:rl_nojr"+vsn, "broadcast", `{"event":"y","payload":{}}`)
		time.Sleep(quiet)
		b.join("1", "rl_nojr"+vsn, `{}`)
		b.expect(1)
		a.send("7", "4", "realtime:rl_nojr"+vsn, "broadcast", `{"event":"x","payload":{}}`)
		a.send("null", "5", "realtime:rl_nojr"+vsn, "broadcast", `{"event":"y","payload":{}}`)
		b.send("null", "6", "realtime:rl_nojr"+vsn, "broadcast", `{"event":"z","payload":{}}`)
		b.collect(2, time.Second, false)
		a.quiet(quiet)
		a.raw(websocket.MessageText, "\xff\xfe")
		a.collect(1, time.Second, false)
	})
	compare(t, "channel_limit", func(r *run) {
		c := r.dial("a", "2.0.0")
		for i := range 101 {
			ref := fmt.Sprint(i + 1)
			c.join(ref, "rl_lim"+ref, `{}`)
		}
		c.expectAny(101) // channels answer independently
	})
}

func TestJoinPayload(t *testing.T) {
	for i, cfg := range []string{
		`{"broadcast":{"ack":"TRUE","self":"true"},"presence":{"key":"","enabled":"false"},"private":"false"}`,
		`{"broadcast":{"ack":3},"presence":7,"private":"x"}`,
		`{"broadcast":null,"presence":{"key":"5","enabled":true}}`,
		`{"private":null}`,
		`{"broadcast":[1],"postgres_changes":[null]}`,
		`{"presence":{"key":{"a":1},"enabled":true}}`,
		`[]`,
		`null`,
		`{"broadcast":{"replay":{"limit":2}}}`,
		`{"presence":{"key":"` + strings.Repeat("k", 1100) + `"}}`,
		`{"unknown":1}`,
		`{"postgres_changes":null}`,
		`{"presence":{"key":5}}`,
		`{"presence":null}`,
	} {
		compare(t, fmt.Sprint(i), func(r *run) {
			c := r.dial("a", "2.0.0")
			c.join("1", fmt.Sprint("rl_jp", i), cfg)
			c.collect(2, 7*time.Second, false)
			c.binary("1", "2", fmt.Sprint("rl_jp", i), "e", "", 1, `{"a":1}`)
			c.quiet(quiet)
		})
	}
}
