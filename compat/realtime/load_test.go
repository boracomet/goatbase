//go:build compat

package realtime

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestIdleConnections measures the memory of idle connections, each with one
// joined channel. It needs PID, the process of the server, which must allow
// that many users: TENANT_MAX_CONCURRENT_USERS=2000.
func TestIdleConnections(t *testing.T) {
	pid := os.Getenv("PID")
	if pid == "" {
		t.Skip("PID is not set")
	}
	n, _ := strconv.Atoi(env("CONNECTIONS", "1000"))
	rss := func() int {
		out, _ := exec.Command("ps", "-o", "rss=", "-p", pid).Output()
		kb, _ := strconv.Atoi(strings.TrimSpace(string(out)))
		return kb
	}
	cpu := func() string {
		out, _ := exec.Command("ps", "-o", "time=", "-p", pid).Output()
		return strings.TrimSpace(string(out))
	}
	r := &run{TB: t, target: goatbase}
	warm := r.dial("warm", "2.0.0")
	warm.join("1", "rl_load", `{}`)
	warm.expect(1)
	time.Sleep(2 * time.Second)
	before := rss()
	clients := make([]*client, n)
	for i := range clients {
		clients[i] = r.dial("c", "2.0.0")
		clients[i].join("1", fmt.Sprint("rl_load", i%100), `{"presence":{"key":"k","enabled":true}}`)
	}
	for _, c := range clients {
		c.expect(2)
	}
	for _, l := range r.log {
		if !strings.Contains(l, `"status":"ok"`) && !strings.Contains(l, "presence_state") {
			t.Fatal(l)
		}
	}
	peak := rss()
	start := cpu()
	for range 4 { // heartbeats every 15 s, twice as often as realtime-js
		time.Sleep(15 * time.Second)
		for _, c := range clients {
			c.send("null", "2", "phoenix", "heartbeat", "{}")
		}
	}
	time.Sleep(time.Second)
	after := rss()
	t.Logf("%d connections: %d KB before, %d KB right after the joins, %d KB idle: %.1f KB per connection; CPU time in a minute: %s -> %s",
		n, before, peak, after, float64(after-before)/float64(n), start, cpu())
}
