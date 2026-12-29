package lite

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

const annID, bobID = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"

func testUsers(svc, key string) map[string]string {
	user := func(id string) string {
		return sign(gojwt.MapClaims{"sub": id, "role": "authenticated", "aud": "authenticated", "exp": time.Now().Add(time.Hour).Unix(), "app_metadata": map[string]any{"team": "red"}}, key)
	}
	return map[string]string{"anon": "", "svc": svc, "ann": user(annID), "bob": user(bobID)}
}

func restRequests() (out []string) {
	for _, line := range strings.Split(compareRequests, "\n") {
		if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
			out = append(out, line)
		}
	}
	return
}

// request sends a line of compareRequests: who METHOD path [body or -] [| Header: v; …].
// A leading ~ marks an answer that differs from the official one on purpose.
func (f *fixture) request(line string, who map[string]string) reply {
	f.Helper()
	p := strings.SplitN(strings.TrimPrefix(line, "~"), " ", 4)
	var body any
	var headers []string
	if len(p) == 4 {
		b, h, _ := strings.Cut(p[3], " | ")
		if b != "-" {
			body = b
		}
		for _, x := range strings.Split(h, "; ") {
			if k, v, ok := strings.Cut(x, ": "); ok {
				headers = append(headers, k, v)
			}
		}
	}
	return f.do(p[1], "/rest/v1/"+p[2], who[p[0]], body, headers...)
}

func (r reply) golden() string {
	return fmt.Sprintf("  %d %q %q %s", r.code, r.header.Get("Content-Range"), r.header.Get("Location"), strings.ReplaceAll(r.body, "\n", `\n`))
}

// TestREST repeats the requests of TestCompare. testdata/rest.golden holds the
// answers from the last time they agreed with the official server, which is
// written by running TestCompare with LITE_GOLDEN=1.
func TestREST(t *testing.T) {
	b, err := os.ReadFile("testdata/rest.golden")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(string(b), "\n")
	f := start(t)
	f.exec(compareSchema)
	who := testUsers(f.svc, secret)
	for i, line := range restRequests() {
		if 2*i+1 >= len(want) || want[2*i] != line {
			t.Fatalf("testdata/rest.golden is out of date at %q", line)
		}
		if got := f.request(line, who).golden(); got != want[2*i+1] {
			t.Errorf("%s\ngot  %s\nwant %s", line, got, want[2*i+1])
		}
	}
}

// What PostgreSQL mode has and this one answers with a clear error.
func TestRESTUnsupported(t *testing.T) {
	f := start(t)
	f.exec(`create table t (id integer primary key, a text, n int); alter table t enable row level security; create policy p on t using (true) with check (true);
insert into t values (1, 'x', 5)`)
	for _, c := range []struct {
		method, path string
		code         int
		want         string
	}{
		{"POST", "rpc/f", 501, "0A000"},
		{"GET", "rpc/f?x=1", 501, "0A000"},
		{"GET", "t?a=fts.x", 501, "0A000"},
		{"GET", "t?a=match.x", 501, "0A000"},
		{"GET", "t?select=n.sum()", 400, "PGRST123"},
		{"DELETE", "t", 400, "21000"},
		{"PATCH", "t", 400, "21000"},
	} {
		f.fails(c.path, f.do(c.method, "/rest/v1/"+c.path, "", `{"a":"y"}`), c.code, c.want)
	}
	f.want("untouched", f.do("GET", "/rest/v1/t", "", nil), 200, `[{"id":1,"a":"x","n":5}]`)
}

// The schema can change while the server runs.
func TestRESTSchemaChange(t *testing.T) {
	f := start(t)
	f.fails("before", f.do("GET", "/rest/v1/t", f.svc, nil), 404, "PGRST205")
	f.exec(`create table t (id serial primary key, "odd ""name" text default 'd')`)
	f.want("insert", f.do("POST", "/rest/v1/t", f.svc, `{}`, "Prefer", "return=representation"), 201, `[{"id":1,"odd \"name":"d"}]`)
	f.exec(`alter table t add column b boolean default true`)
	f.want("column", f.do("GET", "/rest/v1/t?b=is.true", f.svc, nil), 200, `[{"id":1,"odd \"name":"d","b":true}]`)
	f.exec(`drop table t`)
	f.fails("after", f.do("GET", "/rest/v1/t", f.svc, nil), 404, "PGRST205")
}
