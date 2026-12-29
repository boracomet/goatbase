//go:build compat

// Package realtime runs the same websocket scripts against the official
// Realtime and against GoatBase and compares every frame.
//
//	go test -tags compat ./compat/realtime
//
// Both servers must run. The addresses and database containers can be changed
// with OFFICIAL_URL, OFFICIAL_DB, GOATBASE_URL and GOATBASE_DB.
package realtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

var (
	official = &target{name: "official", url: env("OFFICIAL_URL", "http://localhost:8100"), db: env("OFFICIAL_DB", "supabase-db")}
	goatbase = &target{name: "goatbase", url: env("GOATBASE_URL", "http://localhost:8013"), db: env("GOATBASE_DB", "goatbase-db")}
	dotenv   = readEnv("../../.env")
)

func readEnv(path string) map[string]string {
	m := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok && !strings.HasPrefix(k, "#") {
			m[k] = strings.Trim(v, `"'`)
		}
	}
	return m
}

type target struct{ name, url, db string }

// sql runs statements as the postgres role.
func (s *target) sql(t testing.TB, q string) string {
	t.Helper()
	cmd := exec.Command("docker", "exec", "-i", s.db, "psql", "-U", "postgres", "-d", "postgres", "-qAt", "-v", "ON_ERROR_STOP=1")
	cmd.Stdin = strings.NewReader(q)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", s.name, err, out)
	}
	return strings.TrimSpace(string(out))
}

func token(claims map[string]any) string {
	enc := base64.RawURLEncoding.EncodeToString
	p, _ := json.Marshal(claims)
	s := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc(p)
	m := hmac.New(sha256.New, []byte(dotenv["JWT_SECRET"]))
	m.Write([]byte(s))
	return s + "." + enc(m.Sum(nil))
}

const (
	alice = "11111111-1111-4111-8111-111111111111"
	bob   = "22222222-2222-4222-8222-222222222222"
)

func userToken(sub string, ttl time.Duration) string {
	return token(map[string]any{"role": "authenticated", "sub": sub, "aud": "authenticated", "iat": time.Now().Unix(), "exp": time.Now().Add(ttl).Unix()})
}

// run is one execution of a script against one target; everything that is
// logged is compared.
type run struct {
	testing.TB
	*target
	log []string
}

func (r *run) logf(f string, a ...any) { r.log = append(r.log, fmt.Sprintf(f, a...)) }

type script func(r *run)

// compare runs the script against both targets, in parallel with others.
func compare(t *testing.T, name string, f script) {
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		compareNow(t, f)
	})
}

// compareAlone is compare for scripts that others would disturb.
func compareAlone(t *testing.T, name string, f script) {
	t.Run(name, func(t *testing.T) { compareNow(t, f) })
}

func compareNow(t *testing.T, f script) {
	a, b := &run{TB: t, target: official}, &run{TB: t, target: goatbase}
	done := make(chan any, 2)
	for _, r := range []*run{a, b} {
		if os.Getenv("ONLY") != "" && os.Getenv("ONLY") != r.name {
			done <- nil
			continue
		}
		go func() {
			ok := false
			defer func() {
				if !ok {
					t.Errorf("%s: script stopped early", r.name)
				}
				done <- nil
			}()
			f(r)
			ok = true
		}()
	}
	<-done
	<-done
	if os.Getenv("SHOW") != "" || os.Getenv("ONLY") != "" {
		t.Logf("official:\n%s", strings.Join(a.log, "\n"))
		if os.Getenv("ONLY") != "" {
			t.Logf("goatbase:\n%s", strings.Join(b.log, "\n"))
			return
		}
	}
	for i := 0; i < len(a.log) || i < len(b.log); i++ {
		x, y := "(nothing)", "(nothing)"
		if i < len(a.log) {
			x = a.log[i]
		}
		if i < len(b.log) {
			y = b.log[i]
		}
		if x != y {
			t.Errorf("line %d\n  official: %s\n  goatbase: %s", i+1, x, y)
		}
	}
}

type client struct {
	*run
	name   string
	v2     bool
	ws     *websocket.Conn
	frames chan string
}

func (r *run) dial(name, vsn string, query ...string) *client {
	key := dotenv["ANON_KEY"]
	q := url.Values{"apikey": {key}, "vsn": {vsn}}
	for i := 0; i+1 < len(query); i += 2 {
		q.Set(query[i], query[i+1])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, strings.Replace(r.url, "http", "ws", 1)+"/realtime/v1/websocket?"+q.Encode(), nil)
	if err != nil {
		if res != nil {
			b, _ := io.ReadAll(res.Body)
			r.logf("%s: connect %d %s", name, res.StatusCode, normalize(b))
		} else {
			r.logf("%s: connect error", name)
			r.Errorf("%s: %v", r.target.name, err)
		}
		return nil
	}
	ws.SetReadLimit(-1)
	c := &client{run: r, name: name, v2: vsn == "2.0.0", ws: ws, frames: make(chan string, 1000)}
	go func() {
		defer close(c.frames)
		for {
			typ, b, err := ws.Read(context.Background())
			if err != nil {
				if s := websocket.CloseStatus(err); s != -1 {
					c.frames <- fmt.Sprintf("closed %d", s)
				} else {
					c.frames <- "closed"
				}
				return
			}
			if typ == websocket.MessageBinary {
				c.frames <- decodeBinary(b)
			} else {
				c.frames <- normalize(b)
			}
		}
	}()
	r.Cleanup(func() { ws.CloseNow() })
	return c
}

func (c *client) raw(typ websocket.MessageType, b string) {
	if err := c.ws.Write(context.Background(), typ, []byte(b)); err != nil {
		c.logf("%s: write failed", c.name)
	}
}

// send sends a message; payload is JSON and ref "null" stands for no ref.
func (c *client) send(joinRef, ref, topic, event, payload string) {
	q := func(s string) string {
		if s == "null" {
			return s
		}
		b, _ := json.Marshal(s)
		return string(b)
	}
	if c.v2 {
		c.raw(websocket.MessageText, "["+q(joinRef)+","+q(ref)+","+q(topic)+","+q(event)+","+payload+"]")
		return
	}
	c.raw(websocket.MessageText, `{"join_ref":`+q(joinRef)+`,"ref":`+q(ref)+`,"topic":`+q(topic)+`,"event":`+q(event)+`,"payload":`+payload+`}`)
}

func (c *client) join(ref, topic, config string) {
	c.send(ref, ref, "realtime:"+topic, "phx_join", `{"config":`+config+`}`)
}

// binary sends a V2 user broadcast push. enc is 1 for JSON and 0 for binary.
func (c *client) binary(joinRef, ref, topic, event, meta string, enc byte, payload string) {
	topic = "realtime:" + topic
	head := []byte{3, byte(len(joinRef)), byte(len(ref)), byte(len(topic)), byte(len(event)), byte(len(meta)), enc}
	c.raw(websocket.MessageBinary, string(head)+joinRef+ref+topic+event+meta+payload)
}

// expect logs the next n frames, in the order they came.
func (c *client) expect(n int) { c.collect(n, 9*time.Second, false) }

// expectAny is expect for frames that have no fixed order.
func (c *client) expectAny(n int) { c.collect(n, 9*time.Second, true) }

func (c *client) collect(n int, d time.Duration, sorted bool) {
	var got []string
	deadline := time.After(d)
loop:
	for len(got) < n {
		select {
		case f, ok := <-c.frames:
			if !ok {
				break loop
			}
			got = append(got, f)
		case <-deadline:
			got = append(got, "(timeout)")
			break loop
		}
	}
	if sorted {
		sort.Strings(got)
	}
	for _, f := range got {
		c.logf("%s: %s", c.name, f)
	}
}

// quiet logs everything that still comes within d; normally nothing.
func (c *client) quiet(d time.Duration) {
	deadline := time.After(d)
	for {
		select {
		case f, ok := <-c.frames:
			if !ok {
				return
			}
			c.logf("%s: extra %s", c.name, f)
		case <-deadline:
			return
		}
	}
}

func (c *client) close() { c.ws.Close(websocket.StatusNormalClosure, "") }

func decodeBinary(b []byte) string {
	if len(b) < 5 || b[0] != 4 {
		return fmt.Sprintf("binary %x", b)
	}
	t, e, m := int(b[1]), int(b[2]), int(b[3])
	p := b[5:]
	meta := ""
	if m > 0 {
		meta = normalize(p[t+e : t+e+m])
	}
	payload := string(p[t+e+m:])
	if b[4] == 1 {
		payload = normalize([]byte(payload))
	}
	return fmt.Sprintf("user_broadcast topic=%s event=%s meta=%s enc=%d payload=%q", p[:t], p[t:t+e], meta, b[4], payload)
}

var (
	uuidRe    = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	secondsRe = regexp.MustCompile(`-?[0-9]+ seconds ago`)
	oidRe     = regexp.MustCompile(`0x[0-9a-f]+`)
)

// normalize sorts the keys and hides values that differ between two runs.
func normalize(b []byte) string {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return string(b)
	}
	v = walk("", v)
	var o bytes.Buffer
	e := json.NewEncoder(&o)
	e.SetEscapeHTML(false)
	e.Encode(v)
	return strings.TrimSpace(o.String())
}

func walk(key string, v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k := range v {
			v[k] = walk(k, v[k])
		}
		// The ids of postgres_changes bindings are hashes.
		if _, ok := v["id"].(json.Number); ok && (v["event"] != nil || v["schema"] != nil || v["table"] != nil) {
			v["id"] = "<hash>"
		}
	case []any:
		for i := range v {
			v[i] = walk(key, v[i])
			if key == "ids" {
				v[i] = "<hash>"
			}
		}
	case string:
		switch key {
		case "phx_ref", "phx_ref_prev":
			return "<ref>"
		case "commit_timestamp":
			if _, err := time.Parse(time.RFC3339, v); err != nil {
				return v
			}
			return "<time>"
		case "id":
			if v != alice && v != bob {
				return uuidRe.ReplaceAllString(v, "<uuid>")
			}
		}
		return secondsRe.ReplaceAllString(oidRe.ReplaceAllString(v, "<hex>"), "N seconds ago")
	}
	return v
}

// http logs the answer to a request with the given key ("" is the anon key).
func (r *run) http(method, path, key, contentType, body string) {
	r.httpH(method, path, key, contentType, body, nil)
}

func (r *run) httpH(method, path, key, contentType, body string, h map[string]string) {
	if key == "" {
		key = dotenv["ANON_KEY"]
	}
	req, _ := http.NewRequest(method, r.url+"/realtime/v1"+path, strings.NewReader(body))
	req.Header.Set("apikey", key)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.logf("%s %s: error", method, path)
		return
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	r.logf("%s %s: %d %s %s", method, path, res.StatusCode, res.Header.Get("Content-Type"), normalize(b))
}

// fatal is a testing.TB for TestMain, where there is no test yet.
type fatal struct{ testing.TB }

func (fatal) Helper() {}
func (fatal) Fatalf(f string, a ...any) {
	fmt.Fprintf(os.Stderr, f+"\n", a...)
	os.Exit(1)
}
