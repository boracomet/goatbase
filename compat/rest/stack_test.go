//go:build compat

package rest

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"goatbase/internal/config"
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// stack is the official Supabase setup and our handler on the other database,
// both with a fresh fixture.
type stack struct {
	official, ours, anon, service string
	secret                        []byte
}

func psql(t *testing.T, container, file string) {
	t.Helper()
	f, err := os.Open("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := exec.Command("docker", "exec", "-i", container, "psql", "-q", "-U", "postgres", "-d", "postgres")
	c.Stdin = f
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%s in %s: %v\n%s", file, container, err, out)
	}
}

func openStack(t *testing.T) *stack {
	cfg, err := config.Load(env("COMPAT_ENV", "../../.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, db := range []string{env("COMPAT_OFFICIAL_DB", "supabase-db"), env("COMPAT_DB", "goatbase-db")} {
		psql(t, db, "drop.sql")
		t.Cleanup(func() { psql(t, db, "drop.sql") })
		psql(t, db, "fixture.sql")
	}
	s := &stack{official: env("COMPAT_OFFICIAL", "http://localhost:8100") + "/rest/v1", ours: serve(t, cfg),
		anon: cfg.AnonKey, service: cfg.ServiceKey, secret: []byte(cfg.JWTSecret)}
	probe := testCase{Method: "GET", Path: "/rpc/rt_whoami"}
	for range 40 {
		if a, err := send(s.official, probe, s.auth("service")...); err == nil && a.status == 200 {
			time.Sleep(time.Second) // a second reload may follow
			return s
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("the official PostgREST did not pick up the fixture")
	return nil
}

func (s *stack) token(claims string) string {
	c := gojwt.MapClaims{}
	if err := json.Unmarshal([]byte(claims), &c); err != nil {
		panic(err)
	}
	k, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, c).SignedString(s.secret)
	if err != nil {
		panic(err)
	}
	return k
}

func (s *stack) auth(role string) []header {
	apikey, key := s.anon, s.anon
	switch role {
	case "service":
		apikey, key = s.service, s.service
	case "user1", "user2":
		key = s.token(`{"role":"authenticated","sub":"00000000-0000-0000-0000-00000000000` + role[4:] + `","aud":"authenticated","exp":4102444800}`)
	}
	return []header{{"apikey", apikey}, {"Authorization", "Bearer " + key}}
}

// parseCases reads lines like
//
//	[role] METHOD /path | Header: value << body
func parseCases(t *testing.T, name string) (out []testCase, roles []string) {
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	section, role := "", "service"
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if s, ok := strings.CutPrefix(l, "# "); ok {
			section, role, _ = strings.Cut(s, " @")
			if role == "" {
				role = "service"
			}
			continue
		}
		if l == "" {
			continue
		}
		l, body, hasBody := strings.Cut(l, " << ")
		parts := strings.Split(l, " | ")
		method, path, _ := strings.Cut(parts[0], " ")
		c := testCase{Spec: section, Method: method, Path: path}
		for _, h := range parts[1:] {
			k, v, _ := strings.Cut(h, ": ")
			c.Headers = append(c.Headers, header{k, v})
		}
		if hasBody {
			c.Body, _ = json.Marshal(strings.NewReplacer(`\n`, "\n", `\r`, "\r").Replace(body))
			if !strings.Contains(l, "Content-Type:") {
				c.Headers = append(c.Headers, header{"Content-Type", "application/json"})
			}
		}
		for _, r := range strings.Split(role, ",") {
			c.Name = r
			out, roles = append(out, c), append(roles, r)
		}
	}
	return out, roles
}

// TestStack sends the hand-written cases and a matrix of operators to the
// official gateway and to our handler, in the same order and with commits.
func TestStack(t *testing.T) {
	s := openStack(t)
	all := newTally()
	cases, roles := parseCases(t, "testdata/cases.txt")
	for i, c := range cases {
		all.check(t, c, s.official, s.ours, true, onlyOurs, s.auth(roles[i])...)
	}
	for _, c := range matrix() {
		all.check(t, c, s.official, s.ours, true, nil, s.auth("service")...)
	}
	for _, c := range s.tokens() {
		all.check(t, c, s.official, s.ours, true, nil, header{"apikey", s.anon})
	}
	all.report(t)
}

// onlyOurs removes what other people have in the public schema from OpenAPI.
func onlyOurs(a *answer) {
	normalisePlan(a)
	var doc map[string]any
	if !strings.HasPrefix(a.header.Get("Content-Type"), "application/openapi") || json.Unmarshal(a.body, &doc) != nil {
		return
	}
	for _, k := range []string{"definitions", "paths", "parameters"} {
		m, _ := doc[k].(map[string]any)
		for name := range m {
			n := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(name, "/"), "rpc/"), "rowFilter.")
			if !strings.HasPrefix(strings.TrimPrefix(n, "body."), "rt_") && len(n) > 0 && k != "parameters" ||
				k == "parameters" && strings.Contains(name, ".") && !strings.HasPrefix(strings.TrimPrefix(n, "body."), "rt_") {
				delete(m, name)
			}
		}
	}
	a.body, _ = json.Marshal(doc)
	a.header.Del("Content-Length")
}

// TestReload changes the schema and expects the cache to follow without a
// NOTIFY, through the event trigger of the image.
func TestReload(t *testing.T) {
	s := openStack(t)
	db := env("COMPAT_DB", "goatbase-db")
	exec1 := func(sql string) {
		if out, err := exec.Command("docker", "exec", db, "psql", "-q", "-U", "postgres", "-c", sql).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	wait := func(path string, status int) {
		t.Helper()
		start := time.Now()
		for time.Since(start) < 5*time.Second {
			if a, err := send(s.ours, testCase{Method: "GET", Path: path}, s.auth("service")...); err == nil && a.status == status {
				t.Logf("%s: %d after %v", path, status, time.Since(start).Round(time.Millisecond))
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s never answered %d", path, status)
	}
	wait("/rt_fresh", 404)
	exec1("create table rt_fresh (id int primary key, nopk int); grant select on rt_fresh to service_role")
	defer exec1("drop table if exists rt_fresh")
	wait("/rt_fresh?select=id,rt_nopk(x)", 400)
	wait("/rt_fresh?select=id", 200)
	exec1("alter table rt_fresh add column extra text")
	wait("/rt_fresh?select=extra", 200)
	// The listener comes back after its connection is lost.
	// The newest one is ours: a development server may have its own.
	exec1("select pg_terminate_backend(pid) from pg_stat_activity where application_name = 'goatbase_rest_listener' order by backend_start desc limit 1")
	exec1("alter table rt_fresh add column later text")
	wait("/rt_fresh?select=later", 200)
	exec1("drop table rt_fresh")
	wait("/rt_fresh", 404)
}

// matrix combines every operator with every column type.
func matrix() (out []testCase) {
	columns := []string{"id", "body", "data", "raw", "tags", "nums", "during", "span", "mood", "at", "day", "t", "big", "real", "dbl", "u",
		"bin", "ip", "search", "data->a", "data->>s", "data->a->b->0", "missing"}
	values := []string{"1", "ok", "{1,2}", "[1,10)", "2020-01-01", `{"s":"str"}`, "*e*", ""}
	add := func(spec, q string) {
		out = append(out, testCase{Spec: spec, Method: "GET", Path: "/rt_docs?select=id&order=id&" + q})
	}
	for i, c := range columns {
		key := url.QueryEscape(c)
		for j, op := range []string{"eq", "neq", "gt", "gte", "lt", "lte", "like", "ilike", "match", "imatch", "cs", "cd", "ov", "sl", "sr", "nxl", "nxr", "adj",
			"isdistinct", "fts", "plfts", "phfts", "wfts", "fts(english)"} {
			for k := range 2 {
				add("matrix operators", key+"="+op+"."+url.QueryEscape(values[(i+j+k*3)%len(values)]))
			}
		}
		for _, v := range []string{"is.null", "not.is.null", "is.not_null", "is.true", "is.unknown", "is.x", "in.(1,ok)", "not.in.(1)", `in.("a,b","c\"d")`,
			"eq(any).{1,2}", "like(all).{*a*,*b*}", "not.eq(all).{1}", "is(any).null", "in(any).(1)"} {
			add("matrix lists", key+"="+url.QueryEscape(v))
		}
		for _, cast := range []string{"", "::text", "::int", "::jsonb", "::nope", ".sum()", ".count()", "::numeric(3,1)"} {
			out = append(out, testCase{Spec: "matrix select", Method: "GET", Path: "/rt_docs?order=id&select=id,v:" + key + cast})
		}
		for _, o := range []string{"", ".desc", ".asc.nullsfirst", ".desc.nullslast", ".nullsfirst", ".up"} {
			out = append(out, testCase{Spec: "matrix order", Method: "GET", Path: "/rt_docs?select=id&order=" + key + o + ",id"})
		}
	}
	return out
}

// tokens are requests with all kinds of valid and invalid credentials.
func (s *stack) tokens() (out []testCase) {
	add := func(name, auth string) {
		for _, m := range []string{"GET", "HEAD"} {
			c := testCase{Spec: "tokens", Name: name, Method: m, Path: "/rpc/rt_whoami"}
			c.Headers = []header{{"Authorization", auth}}
			out = append(out, c)
		}
	}
	now := time.Now().Unix()
	for name, claims := range map[string]string{
		"valid":               `{"role":"authenticated"}`,
		"no role":             `{"sub":"x"}`,
		"unknown role":        `{"role":"nope"}`,
		"forbidden role":      `{"role":"postgres"}`,
		"role with quotes":    `{"role":"anon\"; drop table rt_nopk; --"}`,
		"empty role":          `{"role":""}`,
		"null role":           `{"role":null}`,
		"number role":         `{"role":5}`,
		"object role":         `{"role":{"a":1}}`,
		"expired":             fmt.Sprintf(`{"role":"anon","exp":%d}`, now-100),
		"expired in skew":     fmt.Sprintf(`{"role":"anon","exp":%d}`, now-10),
		"not yet":             fmt.Sprintf(`{"role":"anon","nbf":%d}`, now+100),
		"not yet in skew":     fmt.Sprintf(`{"role":"anon","nbf":%d}`, now+10),
		"future iat":          fmt.Sprintf(`{"role":"anon","iat":%d}`, now+100),
		"exp string":          `{"role":"anon","exp":"soon"}`,
		"nbf string":          `{"role":"anon","nbf":"1"}`,
		"iat bool":            `{"role":"anon","iat":true}`,
		"exp null":            `{"role":"anon","exp":null}`,
		"exp float":           fmt.Sprintf(`{"role":"anon","exp":%d.5}`, now+1000),
		"exp huge":            `{"role":"anon","exp":1e30}`,
		"expired and not yet": fmt.Sprintf(`{"role":"anon","exp":%d,"nbf":%d}`, now-100, now+100),
		"aud number":          `{"role":"anon","aud":5}`,
		"aud list":            `{"role":"anon","aud":["a","b"]}`,
		"aud mixed":           `{"role":"anon","aud":["a",1]}`,
		"unicode claim":       `{"role":"anon","n":"çığ <&> \u0001"}`,
	} {
		add(name, "Bearer "+s.token(claims))
	}
	good := s.token(`{"role":"service_role"}`)
	p := strings.Split(good, ".")
	other := &stack{secret: []byte("another secret that is long enough 123")}
	b := base64.RawURLEncoding.EncodeToString
	for name, h := range map[string]string{
		"wrong secret":      "Bearer " + other.token(`{"role":"service_role"}`),
		"cut signature":     "Bearer " + good[:len(good)-4],
		"no signature":      "Bearer " + p[0] + "." + p[1] + ".",
		"changed payload":   "Bearer " + p[0] + "." + b([]byte(`{"role":"postgres"}`)) + "." + p[2],
		"alg none":          "Bearer " + b([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + p[1] + ".",
		"alg none signed":   "Bearer " + b([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + p[1] + "." + p[2],
		"alg None":          "Bearer " + b([]byte(`{"alg":"None"}`)) + "." + p[1] + "." + p[2],
		"alg HS512":         "Bearer " + b([]byte(`{"alg":"HS512"}`)) + "." + p[1] + "." + p[2],
		"alg RS256":         "Bearer " + b([]byte(`{"alg":"RS256"}`)) + "." + p[1] + "." + p[2],
		"alg ES256 no kid":  "Bearer " + b([]byte(`{"alg":"ES256"}`)) + "." + p[1] + "." + p[2],
		"alg ES256 bad kid": "Bearer " + b([]byte(`{"alg":"ES256","kid":"nope"}`)) + "." + p[1] + "." + p[2],
		"alg missing":       "Bearer " + b([]byte(`{}`)) + "." + p[1] + "." + p[2],
		"header not json":   "Bearer abc." + p[1] + "." + p[2],
		"two parts":         "Bearer a.b",
		"four parts":        "Bearer a.b.c.d",
		"one part":          "Bearer abc",
		"empty parts":       "Bearer ..",
		"lower case scheme": "bearer " + good,
		"two spaces":        "Bearer  " + good,
		"trailing space":    "Bearer " + good + " ",
		"basic":             "Basic dXNlcjpwYXNz",
		"token without it":  good,
	} {
		add(name, h)
	}
	return out
}
