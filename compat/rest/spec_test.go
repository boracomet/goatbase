//go:build compat

package rest

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"goatbase/internal/config"
	"goatbase/internal/jwt"
	"goatbase/internal/rest"
)

const specSecret = "reallyreallyreallyreallyverysafe"

// specConfigs mirrors the containers that spec.sh starts.
var specConfigs = []struct {
	name, port string
	schemas    []string
	path       []string
	maxRows    int
	env        map[string]string
}{
	{name: "base", port: "8121"},
	{name: "aggregates", port: "8122", env: map[string]string{"PGRST_DB_AGGREGATES_ENABLED": "true"}},
	{name: "plan", port: "8123", env: map[string]string{"PGRST_DB_PLAN_ENABLED": "true"}},
	{name: "limited", port: "8124", maxRows: 2},
	{name: "schemas", port: "8125", schemas: []string{"v1", "v2", `SPECIAL "@/\#~_-`}},
	{name: "paths", port: "8126", path: []string{"public", "extensions", `EXTRA "@/\#~_-`}},
	{name: "unicode", port: "8127", schemas: []string{"تست"}},
	{name: "root", port: "8128", env: map[string]string{"PGRST_DB_ROOT_SPEC": "root"}},
	{name: "openapi", port: "8129", env: map[string]string{"PGRST_OPENAPI_MODE": "ignore-privileges",
		"PGRST_OPENAPI_SECURITY_ACTIVE": "true", "PGRST_OPENAPI_SERVER_PROXY_URI": "https://postgrest.com/openapi.json"}},
	{name: "noopenapi", port: "8130", env: map[string]string{"PGRST_OPENAPI_MODE": "disabled", "PGRST_JWT_AUD": "youraudience"}},
}

// Costs and timings differ between two databases, even with the same data.
var volatilePlan = regexp.MustCompile(`"(?:[A-Z][A-Za-z ]*(?:Cost|Time|Blocks|Usage)|Plan Rows|Plan Width|Total Runtime)": ?[0-9.]+`)

func normalisePlan(a *answer) {
	if t := a.header.Get("Content-Type"); len(t) > 27 && t[:27] == "application/vnd.pgrst.plan+" {
		a.body = volatilePlan.ReplaceAll(a.body, []byte(`"n": 0`))
		a.header.Del("Content-Length")
	}
}

// TestSpecs replays the requests of PostgREST's own test suite, extracted
// from its Haskell specs. It needs the containers of spec.sh.
func TestSpecs(t *testing.T) {
	cases := specCases(t)
	all := newTally()
	for i, sc := range specConfigs {
		t.Run(sc.name, func(t *testing.T) {
			official, ours := specServers(t, i)
			for _, c := range cases {
				if c.Config != sc.name {
					continue
				}
				// In GoatBase the gateway answers CORS.
				cors := slices.ContainsFunc(c.Headers, func(h header) bool { return h[0] == "Origin" })
				all.check(t, c, official, ours, cors, normalisePlan)
			}
		})
	}
	all.report(t)
}

// TestFuzz damages the requests of the specs at random and expects the same
// answer, usually an error, from both. REST_FUZZ is the number of requests,
// REST_SEED repeats a run.
func TestFuzz(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("REST_FUZZ"))
	if n == 0 {
		t.Skip("set REST_FUZZ to the number of requests")
	}
	seed, _ := strconv.ParseUint(os.Getenv("REST_SEED"), 10, 64)
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	t.Logf("REST_SEED=%d", seed)
	rnd := rand.New(rand.NewPCG(seed, 1))
	var cases []testCase
	for _, c := range specCases(t) {
		// Committed writes would let the two databases drift apart.
		commits := slices.ContainsFunc(c.Headers, func(h header) bool { return strings.Contains(h[1], "tx=commit") })
		if (c.Config == "base" || c.Config == "aggregates") && !commits && strings.ContainsAny(c.Path, "?") {
			c.Config = "aggregates"
			cases = append(cases, c)
		}
	}
	official, ours := specServers(t, 1)
	const alphabet = `.,():!*"->_&=|{}[]\\ %0a1+~é;'`
	pieces := []string{"->", "->>", "::", "...", "()", "not.", "any", "(all)", "null", "limit=0", "&order=id", "&offset=1", "&limit=-1",
		"in.(", "eq.", "is.", "fts(", "and=(", "or=(", "!inner", "!left", "count()", ".sum()", "%22", "asc", "nullsfirst", "id", "select="}
	all := newTally()
	for range n {
		c := cases[rnd.IntN(len(cases))]
		path, query, _ := strings.Cut(c.Path, "?")
		q := []rune(query)
		for range 1 + rnd.IntN(3) {
			i := rnd.IntN(len(q) + 1)
			switch k := rnd.IntN(5); {
			case k == 0 && i < len(q):
				q = slices.Delete(q, i, i+1)
			case k == 1 && i < len(q):
				q[i] = []rune(alphabet)[rnd.IntN(len([]rune(alphabet)))]
			case k == 2:
				q = slices.Insert(q, i, []rune(pieces[rnd.IntN(len(pieces))])...)
			case k == 3 && i < len(q):
				q = q[:i+1]
			default:
				q = slices.Insert(q, i, []rune(alphabet)[rnd.IntN(len([]rune(alphabet)))])
			}
		}
		c.Path, c.Spec = path+"?"+string(q), "fuzz"
		// The official server crashes on invalid UTF-8 (500, plain text).
		if u, err := url.QueryUnescape(escape(string(q))); err != nil || !utf8.ValidString(u) {
			continue
		}
		all.check(t, c, official, ours, false, normalisePlan)
	}
	all.report(t)
}

func specCases(t *testing.T) (cases []testCase) {
	if os.Getenv("REST_SPEC") == "" {
		t.Skip("run compat/rest/spec.sh up <postgrest checkout> and set REST_SPEC=1")
	}
	b, err := os.ReadFile("testdata/postgrest_specs.json")
	if err == nil {
		err = json.Unmarshal(b, &cases)
	}
	if err != nil {
		t.Fatal(err)
	}
	return cases
}

func specServers(t *testing.T, i int) (official, ours string) {
	sc := specConfigs[i]
	for k, v := range map[string]string{"PGRST_DB_ANON_ROLE": "postgrest_test_anonymous",
		"PGRST_DB_PRE_REQUEST": "test.switch_role", "PGRST_DB_TX_END": "rollback-allow-override"} {
		t.Setenv(k, v)
	}
	for k, v := range sc.env {
		t.Setenv(k, v)
	}
	cfg := &config.Config{DBHost: "127.0.0.1", DBPort: "5455", DBName: "spec_b", DBPassword: "spec",
		JWTSecret: specSecret, JWTExpiry: 3600, Schemas: sc.schemas, ExtraSearchPath: sc.path, MaxRows: sc.maxRows}
	if cfg.Schemas == nil {
		cfg.Schemas = []string{"test"}
	}
	return "http://127.0.0.1:" + sc.port, serve(t, cfg)
}

// serve runs our implementation in this process.
func serve(t *testing.T, cfg *config.Config) string {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	v, err := jwt.New(cfg.JWTSecret, cfg.JWTJWKS)
	if err != nil {
		t.Fatal(err)
	}
	h, err := rest.New(ctx, cfg, v)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	t.Cleanup(func() { s.Close(); stop() })
	return s.URL
}
