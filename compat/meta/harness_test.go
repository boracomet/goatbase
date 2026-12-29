//go:build compat

// Package meta compares Gobibase's database management API with the official
// postgres-meta: every request goes to both and the answers must agree.
//
//	META_REF   official server (default http://localhost:8100/pg)
//	META_OURS  ./compat/meta/server (default http://localhost:8014/pg)
//	META_KEY   service key; default SERVICE_ROLE_KEY of the file META_ENV
//	META_CLUSTER=1  also create roles and publications, which live outside the
//	           schema pm_test: only for a throwaway database
//
// Both servers must use the same database. Everything is made in the schema
// pm_test, which is dropped before and after.
package meta

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

type side struct {
	name, base string
	saved      map[string]string
	ids        map[string]string
}

var (
	ref  = &side{name: "official", base: env("META_REF", "http://localhost:8100/pg")}
	ours = &side{name: "gobibase", base: env("META_OURS", "http://localhost:8014/pg")}
	key  = env("META_KEY", dotenv(env("META_ENV", "../../.env"))["SERVICE_ROLE_KEY"])

	compared  int
	different []string
	known     []string
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func dotenv(file string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(file)
	if err != nil {
		return out
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok && !strings.HasPrefix(k, "#") {
			out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return out
}

// call is one request. {{name}} is replaced by an id saved before from the
// same server's answer.
type call struct {
	method, path string
	body         string
	save         string // name for the id of the answer
	ctype        string // default application/json when there is a body
	known        string // why the answers may differ
}

func (c call) String() string {
	b := c.body
	if len(b) > 90 {
		b = b[:90] + "…"
	}
	return c.method + " " + c.path + " " + b
}

type answer struct {
	status int
	ctype  string
	body   string
}

var client = &http.Client{Timeout: 50 * time.Second}

func (s *side) send(c call) (answer, error) {
	fill := func(v string) string {
		for k, x := range s.saved {
			v = strings.ReplaceAll(v, "{{"+k+"}}", x)
		}
		return v
	}
	var body io.Reader
	if c.body != "" {
		body = strings.NewReader(fill(c.body))
	}
	req, err := http.NewRequest(c.method, s.base+fill(c.path), body)
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("apikey", key)
	req.Header.Set("Authorization", "Bearer "+key)
	if c.ctype != "" {
		req.Header.Set("Content-Type", c.ctype)
	} else if c.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if c.save != "" {
		var o struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(b, &o)
		s.saved[c.save] = strings.Trim(string(o.ID), `"`)
	}
	return answer{res.StatusCode, res.Header.Get("Content-Type"), string(b)}, err
}

var (
	bigNumber = regexp.MustCompile(`\b\d{5,}\b`)
	moving    = regexp.MustCompile(`"active_connections":\d+|"date":"[^"]*"`)
)

// normal numbers the ids in order of appearance, since objects made for each
// server in turn get other ids.
func (s *side) normal(a answer) string {
	b := moving.ReplaceAllString(a.body, "…")
	if s.ids != nil {
		b = bigNumber.ReplaceAllStringFunc(b, func(n string) string {
			if _, ok := s.ids[n]; !ok {
				s.ids[n] = fmt.Sprintf("#%d", len(s.ids))
			}
			return s.ids[n]
		})
	}
	return fmt.Sprintf("%d %s\n%s", a.status, a.ctype, b)
}

func compare(t *testing.T, c call, want, got answer) {
	t.Helper()
	compared++
	w, g := ref.normal(want), ours.normal(got)
	if w == g {
		return
	}
	if c.known != "" {
		known = append(known, c.String()+": "+c.known)
		return
	}
	different = append(different, c.String())
	at := 0
	for at < len(w) && at < len(g) && w[at] == g[at] {
		at++
	}
	cut := func(s string) string { return s[max(0, at-150):min(len(s), at+250)] }
	t.Errorf("%s\n official: %s\n gobibase: %s", c, cut(w), cut(g))
}

// same sends requests that change nothing to both servers.
func same(t *testing.T, calls ...call) {
	t.Helper()
	for _, c := range calls {
		w, err := ref.send(c)
		if err != nil {
			t.Fatal(err)
		}
		g, err := ours.send(c)
		if err != nil {
			t.Fatal(err)
		}
		compare(t, c, w, g)
	}
}

// inTurn runs all steps on one server and, after a reset, on the other.
func inTurn(t *testing.T, calls ...call) {
	t.Helper()
	var answers [2][]answer
	for i, s := range []*side{ref, ours} {
		reset(t)
		s.saved, s.ids = map[string]string{}, map[string]string{}
		for _, c := range calls {
			a, err := s.send(c)
			if err != nil {
				t.Fatal(c, err)
			}
			answers[i] = append(answers[i], a)
		}
	}
	for i, c := range calls {
		compare(t, c, answers[0][i], answers[1][i])
	}
	ref.ids, ours.ids = nil, nil
}

func sqlBody(sql string) string {
	b, _ := json.Marshal(map[string]string{"query": sql})
	return string(b)
}

func run(sql string) error {
	a, err := ref.send(call{method: "POST", path: "/query", body: sqlBody(sql)})
	if err == nil && a.status != 200 {
		err = fmt.Errorf("%d %s", a.status, a.body)
	}
	return err
}

const drop = "drop schema if exists pm_test cascade; "

func reset(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile("testdata/fixture.sql")
	if err == nil {
		err = run(drop + "create schema pm_test; " + string(b))
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	if err := run(drop); err != nil {
		fmt.Println("cleaning up:", err)
		code = 1
	}
	fmt.Printf("%d requests compared, %d differ, %d differ as expected\n", compared, len(different), len(known))
	for _, d := range different {
		fmt.Println("  differs:", d)
	}
	for _, d := range known {
		fmt.Println("  expected:", d)
	}
	os.Exit(code)
}
