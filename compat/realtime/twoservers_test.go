//go:build compat

package realtime

import (
	"os"
	"strings"
	"testing"
	"time"
)

// TestTwoServers checks that two Gobibase servers on one database leave each
// other's subscriptions alone. GOBIBASE_URL2 is the second one.
func TestTwoServers(t *testing.T) {
	url := os.Getenv("GOBIBASE_URL2")
	if url == "" {
		t.Skip("GOBIBASE_URL2 is not set")
	}
	second := *gobibase
	second.url = url
	var clients []*client
	for _, s := range []*target{gobibase, &second} {
		r := &run{TB: t, target: s}
		c := r.dial("c", "2.0.0")
		c.send("1", "1", "realtime:rl_all_two", "phx_join", `{"config":{"private":true,"postgres_changes":[{"event":"INSERT","schema":"public","table":"rl_items"}]},"access_token":"`+userToken(alice, time.Hour)+`"}`)
		c.expect(2)
		clients = append(clients, c)
	}
	gobibase.sql(t, `insert into rl_items values (71,'two'); select realtime.send('{"n":1}', 'ev', 'rl_all_two'); delete from rl_items where id = 71;`)
	for i, c := range clients {
		c.expectAny(2)
		got := strings.Join(c.log[2:], "\n")
		if strings.Count(got, `"name":"two"`) != 1 || strings.Count(got, "event=ev") != 1 {
			t.Errorf("server %d: %s", i+1, got)
		}
		c.quiet(quiet)
		if len(c.log) != 4 {
			t.Errorf("server %d: %q", i+1, c.log[4:])
		}
	}
}
