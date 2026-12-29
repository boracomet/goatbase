package lite

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"goatbase/internal/config"
	"goatbase/internal/gateway"
	"goatbase/internal/jwt"
)

const secret = "a-test-secret-of-more-than-32-characters"

type fixture struct {
	*testing.T
	s    *Server
	url  string
	anon string
	svc  string
	dir  string
}

// start runs a server behind the gateway. env holds .env names and values.
func start(t *testing.T, env ...string) *fixture {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GOTRUE_") || k == "API_EXTERNAL_URL" || k == "PORT" {
			t.Setenv(k, v) // restores it afterwards
			os.Unsetenv(k)
		}
	}
	set := map[string]string{"GOATBASE_DB": "sqlite", "JWT_SECRET": secret, "DASHBOARD_PASSWORD": "x", "GOATBASE_DATA_DIR": t.TempDir(),
		"ENABLE_EMAIL_AUTOCONFIRM": "true", "ENABLE_ANONYMOUS_USERS": "true", "SITE_URL": "http://localhost:3000", "SMTP_HOST": ""}
	for i := 0; i < len(env); i += 2 {
		set[env[i]] = env[i+1]
	}
	for k, v := range set {
		t.Setenv(k, v)
	}
	cfg, err := config.Load(filepath.Join(t.TempDir(), "none"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := jwt.New(cfg.JWTSecret, cfg.JWTJWKS)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(context.Background(), cfg, v)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gateway.New(cfg, s.Services()))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); s.Close() })
	return &fixture{t, s, srv.URL, cfg.AnonKey, cfg.ServiceKey, cfg.DataDir}
}

func (f *fixture) exec(sql string) {
	f.Helper()
	if err := f.s.Exec(context.Background(), sql); err != nil {
		f.Fatalf("%v\n%s", err, sql)
	}
}

type reply struct {
	code   int
	header http.Header
	body   string
}

func (r reply) json() (v any) { json.Unmarshal([]byte(r.body), &v); return }

func (r reply) get(path string) any {
	v := r.json()
	for _, k := range strings.Split(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			v = x[k]
		case []any:
			var i int
			fmt.Sscan(k, &i)
			if i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}

func (r reply) str(path string) string { s, _ := r.get(path).(string); return s }

// do sends a request; token "" means the anonymous key.
func (f *fixture) do(method, path, token string, body any, header ...string) reply {
	f.Helper()
	var rd io.Reader
	switch x := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(x)
	case []byte:
		rd = bytes.NewReader(x)
	default:
		b, _ := json.Marshal(x)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, f.url+path, rd)
	if err != nil {
		f.Fatal(err)
	}
	key := f.anon
	if token == f.svc {
		key = f.svc
	}
	if token == "" {
		token = f.anon
	}
	req.Header.Set("apikey", key)
	req.Header.Set("Authorization", "Bearer "+token)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	c := http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		f.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, res.Header, string(b)}
}

// want compares the status and, unless it is empty, the JSON body.
func (f *fixture) want(what string, r reply, code int, body string) {
	f.Helper()
	if r.code != code {
		f.Errorf("%s: status %d, want %d: %s", what, r.code, code, r.body)
		return
	}
	if body == "" {
		return
	}
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		f.Fatalf("%s: bad expectation: %v", what, err)
	}
	if !reflect.DeepEqual(r.json(), v) {
		f.Errorf("%s: got %s\nwant %s", what, r.body, body)
	}
}

// fails checks the status and the error's code.
func (f *fixture) fails(what string, r reply, code int, errCode string) {
	f.Helper()
	got := r.str("code")
	if s := r.str("error_code"); s != "" {
		got = s
	}
	if r.code != code || got != errCode {
		f.Errorf("%s: status %d code %q, want %d %q: %s", what, r.code, got, code, errCode, r.body)
	}
}

type account struct{ id, email, token, refresh string }

func (f *fixture) account(email string) account {
	f.Helper()
	r := f.do("POST", "/auth/v1/signup", "", map[string]any{"email": email, "password": "correct horse"})
	if r.code != 200 {
		f.Fatalf("signup: %d %s", r.code, r.body)
	}
	return account{r.str("user.id"), email, r.str("access_token"), r.str("refresh_token")}
}

func sign(claims gojwt.MapClaims, key string) string {
	s, _ := gojwt.NewWithClaims(gojwt.SigningMethodHS256, claims).SignedString([]byte(key))
	return s
}

// mailbox is an SMTP server that keeps what it gets.
type mailbox struct {
	mu   sync.Mutex
	mail []string
	port string
}

func newMailbox(t *testing.T) *mailbox {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	m := &mailbox{}
	_, m.port, _ = net.SplitHostPort(l.Addr().String())
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go m.serve(c)
		}
	}()
	return m
}

func (m *mailbox) serve(c net.Conn) {
	defer c.Close()
	fmt.Fprint(c, "220 test\r\n")
	rd := bufio.NewReader(c)
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		switch strings.ToUpper(strings.TrimSpace(line)[:4]) {
		case "DATA":
			fmt.Fprint(c, "354 go\r\n")
			var b strings.Builder
			for {
				line, err := rd.ReadString('\n')
				if err != nil {
					return
				}
				if line == ".\r\n" {
					break
				}
				b.WriteString(line)
			}
			m.mu.Lock()
			m.mail = append(m.mail, strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(b.String(), "=\r\n", ""), "=3D", "="), "&amp;", "&"))
			m.mu.Unlock()
			fmt.Fprint(c, "250 ok\r\n")
		case "QUIT":
			fmt.Fprint(c, "221 bye\r\n")
			return
		default:
			fmt.Fprint(c, "250 ok\r\n")
		}
	}
}

func (m *mailbox) count() int { m.mu.Lock(); defer m.mu.Unlock(); return len(m.mail) }

// link returns the path of the link in a mail counted from the end.
func (m *mailbox) link(t *testing.T, back int) string {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.mail) < back {
		t.Fatalf("no mail")
	}
	s := m.mail[len(m.mail)-back]
	i := strings.Index(s, "/auth/v1/verify")
	if i < 0 {
		t.Fatalf("no link in %s", s)
	}
	s = s[i:]
	return s[:strings.IndexAny(s, "\"' \r\n<")]
}
