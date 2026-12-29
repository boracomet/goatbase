//go:build compat

// Package storage compares Gobibase's storage with the official storage-api:
// every step goes to both servers and the answers must agree.
//
//	ST_REF   official server, without /storage/v1 (default http://localhost:8113)
//	ST_OURS  Gobibase storage                     (default http://localhost:8012/storage/v1)
//	ST_REF_DB, ST_OURS_DB  Postgres containers    (default supabase-db, gobibase-db)
//
// The official server needs a storage folder with extended attributes, which
// a named Docker volume has and a bind mount on macOS does not.
package storage

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

type side struct {
	name, base, prefix, db string
	vars                   map[string]string
}

var (
	ref  = &side{name: "official", base: env("ST_REF", "http://localhost:8113"), prefix: "/storage/v1", db: env("ST_REF_DB", "supabase-db"), vars: map[string]string{}}
	ours = &side{name: "gobibase", base: env("ST_OURS", "http://localhost:8012/storage/v1"), db: env("ST_OURS_DB", "gobibase-db"), vars: map[string]string{}}
	conf = dotenv(env("ST_ENV", "../../.env"))

	service = conf["SERVICE_ROLE_KEY"]
	anon    = conf["ANON_KEY"]
	alice   = token(map[string]any{"role": "authenticated", "sub": aliceID, "aud": "authenticated"}, time.Hour)
	bob     = token(map[string]any{"role": "authenticated", "sub": "00000000-0000-4000-8000-0000000000b0", "aud": "authenticated"}, time.Hour)

	compared, failed int
)

const aliceID = "00000000-0000-4000-8000-0000000000a1"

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

func sign(secret string, claims map[string]any) string {
	enc := base64.RawURLEncoding
	b, _ := json.Marshal(claims)
	in := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc.EncodeToString(b)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(in))
	return in + "." + enc.EncodeToString(m.Sum(nil))
}

func token(claims map[string]any, life time.Duration) string {
	claims["iat"], claims["exp"] = time.Now().Add(-time.Minute).Unix(), time.Now().Add(life).Unix()
	return sign(conf["JWT_SECRET"], claims)
}

func psql(t *testing.T, sql string) {
	t.Helper()
	for _, s := range []*side{ref, ours} {
		cmd := exec.Command("docker", "exec", "-i", s.db, "psql", "-U", "postgres", "-v", "ON_ERROR_STOP=1", "-qAt")
		cmd.Stdin = strings.NewReader(sql)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", s.name, err, out)
		}
	}
}

// call is one request; {{name}} in path, body and headers is replaced by what
// an earlier step saved from the same server.
type call struct {
	name, method, path string
	auth               string // token; "" sends none
	head               map[string]string
	body               string
	save               map[string]string // variable: JSON field or header name
	skipBody           bool              // only status and headers must agree
	skip               []string          // headers that may differ
	do                 func(*side, *http.Request)
	image              bool // compare pictures by format, size and look
}

type answer struct {
	status int
	head   http.Header
	body   string
}

func (s *side) fill(v string) string {
	for k, x := range s.vars {
		v = strings.ReplaceAll(v, "{{"+k+"}}", x)
	}
	return v
}

var client = &http.Client{Transport: &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 4},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: time.Minute}

func (s *side) send(c call) (*answer, error) {
	path := s.fill(c.path)
	if strings.HasPrefix(path, "http") { // a saved Location
		path = path[max(0, strings.Index(path, "/upload/")):]
	}
	req, err := http.NewRequest(c.method, s.base+path, strings.NewReader(s.fill(c.body)))
	if err != nil {
		return nil, err
	}
	if s.prefix != "" {
		req.Header.Set("X-Forwarded-Prefix", s.prefix)
	}
	if c.auth != "" {
		req.Header.Set("Authorization", "Bearer "+c.auth)
	}
	if c.body != "" && c.body[0] == '{' {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range c.head {
		if v == "-" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, s.fill(v))
	}
	if c.do != nil {
		c.do(s, req)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	a := &answer{res.StatusCode, res.Header, string(b)}
	for v, from := range c.save {
		if h := res.Header.Get(from); h != "" {
			s.vars[v] = h
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) == nil && m[from] != nil {
			s.vars[v] = fmt.Sprint(m[from])
		} else if _, rest, ok := strings.Cut(a.body, "<"+from+">"); ok {
			s.vars[v], _, _ = strings.Cut(rest, "<")
		}
	}
	return a, nil
}

var (
	jwtRe  = regexp.MustCompile(`eyJ[\w-]+\.[\w-]+\.[\w-]+`)
	uuidRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	timeRe = regexp.MustCompile(`\d{4}-\d\d-\d\d[T ]\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d(:?\d\d)?)`)
	unixRe = regexp.MustCompile(`"(iat|exp)":\d+`)
	tusRe  = regexp.MustCompile(`(/upload/resumable(?:/sign)?/)([\w-]+)`)
)

// normalize hides what may differ: ids, times, signatures and addresses.
func (s *side) normalize(v string) string {
	v = jwtRe.ReplaceAllStringFunc(v, func(t string) string {
		p := strings.Split(t, ".")
		h, _ := base64.RawURLEncoding.DecodeString(p[0])
		c, _ := base64.RawURLEncoding.DecodeString(p[1])
		return "JWT(" + string(h) + unixRe.ReplaceAllString(string(c), `"$1":0`) + ")"
	})
	v = tusRe.ReplaceAllStringFunc(v, func(m string) string {
		p := tusRe.FindStringSubmatch(m)
		id, _ := base64.RawURLEncoding.DecodeString(p[2])
		return p[1] + string(id)
	})
	v = uuidRe.ReplaceAllString(v, "<uuid>")
	return timeRe.ReplaceAllString(v, "<time>")
}

var compareHeaders = []string{"Content-Type", "Content-Length", "Cache-Control", "Etag", "Last-Modified", "Expires",
	"Accept-Ranges", "Content-Range", "Content-Disposition", "Content-Encoding", "Content-Language", "X-Robots-Tag",
	"X-Transformations", "Vary", "Location", "Tus-Resumable", "Tus-Version", "Tus-Extension", "Tus-Max-Size", "Tus-Complete",
	"Upload-Offset", "Upload-Length", "Upload-Metadata", "Upload-Expires", "Upload-Defer-Length", "Supabase-Object-Id",
	"Supabase-Object-Version-Id", "X-Amz-Bucket-Region", "X-Amz-Meta-Color", "X-Amz-Missing-Meta", "X-Amz-Version-Id",
	"Access-Control-Expose-Headers", "Access-Control-Allow-Headers", "Access-Control-Allow-Methods"}

func (s *side) headers(a *answer, skip []string) string {
	var out []string
	for _, k := range compareHeaders {
		v := strings.Join(a.head.Values(k), ", ")
		for _, x := range skip {
			if strings.EqualFold(x, k) {
				v = ""
			}
		}
		// Go sends no Content-Type or Content-Length with a 304, and a length
		// of 0 where Node leaves it out.
		if v == "" || (k == "Content-Length" && v == "0") || (a.status == 304 && strings.HasPrefix(k, "Content-")) {
			continue
		}
		switch k {
		case "Last-Modified", "Expires":
			if _, err := http.ParseTime(v); err == nil {
				v = "<date>"
			}
		case "Location":
			v = strings.Replace(strings.Replace(v, conf["SUPABASE_PUBLIC_URL"], "<base>", 1), ref.base, "<base>", 1)
		}
		out = append(out, k+": "+s.normalize(v))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func (s *side) render(a *answer, c call) string {
	b := "(not compared)"
	if c.image && a.status == 200 {
		b = describe(a.body)
	} else if !c.skipBody {
		if b = s.normalize(a.body); !printable(b) || len(b) > 4000 {
			b = fmt.Sprintf("%d bytes, sha256 %x", len(a.body), sha256.Sum256([]byte(a.body)))
		}
	}
	return fmt.Sprintf("%d\n%s\n\n%s", a.status, s.headers(a, c.skip), b)
}

func printable(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r == 0xfffd || (r < 32 && r != '\n' && r != '\r' && r != '\t') })
}

// run sends the steps in order and compares each.
func run(t *testing.T, steps ...call) {
	t.Helper()
	for _, c := range steps {
		name := c.name
		if name == "" {
			name = c.method + " " + c.path
		}
		t.Run(name, func(t *testing.T) {
			compared++
			a, err := ref.send(c)
			if err != nil {
				failed++
				t.Fatalf("official: %v", err)
			}
			b, err := ours.send(c)
			if err != nil {
				failed++
				t.Fatalf("gobibase: %v", err)
			}
			want, got := ref.render(a, c), ours.render(b, c)
			if want == got && c.image && a.status == 200 {
				if d := distance(a.body, b.body); d > maxDistance {
					got += fmt.Sprintf("\nlooks different: mean distance %.1f", d)
				} else {
					t.Logf("mean distance %.2f", d)
				}
			}
			if want != got {
				failed++
				t.Errorf("\n--- official\n%s\n--- gobibase\n%s", want, got)
			} else if testing.Verbose() {
				t.Logf("%s", got)
			}
		})
	}
}

func form(fields [][2]string, fileType, content string) (body, contentType string) {
	var b bytes.Buffer
	for _, f := range fields {
		fmt.Fprintf(&b, "--stBoundary\r\nContent-Disposition: form-data; name=%q\r\n\r\n%s\r\n", f[0], f[1])
	}
	fmt.Fprintf(&b, "--stBoundary\r\nContent-Disposition: form-data; name=\"\"; filename=\"blob\"\r\nContent-Type: %s\r\n\r\n%s\r\n--stBoundary--\r\n", fileType, content)
	return b.String(), "multipart/form-data; boundary=stBoundary"
}

func upload(path, auth, content string, head map[string]string) call {
	h := map[string]string{"Content-Type": "text/plain", "Cache-Control": "max-age=60"}
	for k, v := range head {
		h[k] = v
	}
	return call{name: "upload " + path, method: "POST", path: "/object/" + path, auth: auth, body: content, head: h}
}

func bucket(id, opts string) call {
	return call{name: "create bucket " + id, method: "POST", path: "/bucket", auth: service, body: `{"id":"` + id + `","name":"` + id + `"` + opts + `}`}
}

// reset removes everything a run left behind; triggers keep the tables from
// being emptied by hand, hence the setting. st-backend is spared: a Gobibase
// tested with the s3 backend can keep its files there.
const reset = `
SET storage.allow_delete_query='true';
DELETE FROM storage.s3_multipart_uploads WHERE bucket_id LIKE 'st-%' AND bucket_id<>'st-backend';
DELETE FROM storage.objects WHERE bucket_id LIKE 'st-%' AND bucket_id<>'st-backend';
DELETE FROM storage.buckets_analytics WHERE name LIKE 'st-%';
DELETE FROM storage.buckets WHERE id LIKE 'st-%' AND id<>'st-backend';
DROP POLICY IF EXISTS st_own ON storage.objects;
DROP POLICY IF EXISTS st_read ON storage.objects;
DROP POLICY IF EXISTS st_small ON storage.objects;
DROP POLICY IF EXISTS st_op ON storage.objects;
DROP POLICY IF EXISTS st_buckets ON storage.buckets;
`

func TestMain(m *testing.M) {
	code := m.Run()
	fmt.Printf("compared %d requests, %d differ\n", compared, failed)
	os.Exit(code)
}
