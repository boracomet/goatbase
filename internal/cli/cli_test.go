package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"goatbase/internal/gateway"
	"goatbase/internal/jwt"
	"goatbase/internal/lite"
	"goatbase/internal/logs"
	"goatbase/internal/studio"
)

// server starts a project made by Init.
func server(t *testing.T) *Client {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "G") || strings.HasPrefix(k, "JWT") || strings.HasPrefix(k, "API_") {
			t.Setenv(k, v) // restores it afterwards
			os.Unsetenv(k)
		}
	}
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if _, err := Init(env, 8000); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(env, 8000); err == nil {
		t.Error("init replaced a file")
	}
	b, _ := os.ReadFile(env)
	for _, l := range strings.Split(string(b), "\n") { // the config loader sets these for the whole process
		if k, _, ok := strings.Cut(l, "="); ok && l[0] != '#' {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("GOATBASE_DATA_DIR", dir)
	c, err := New(env)
	if err != nil {
		t.Fatal(err)
	}
	v, err := jwt.New(c.cfg.JWTSecret, c.cfg.JWTJWKS)
	if err != nil {
		t.Fatal(err)
	}
	l, err := lite.New(context.Background(), c.cfg, v)
	if err != nil {
		t.Fatal(err)
	}
	s := l.Services()
	s.Logs = logs.New(100)
	p := studio.NewLite(c.cfg, l, studio.Services{Auth: s.Auth, Storage: s.Storage, Rest: s.Rest, Logs: s.Logs})
	s.Studio, s.MCP = p, http.HandlerFunc(p.MCP)
	srv := httptest.NewServer(gateway.New(c.cfg, s))
	t.Cleanup(func() { srv.Close(); l.Close() })
	c.url = srv.URL
	return c
}

func TestTUI(t *testing.T) {
	c := server(t)
	ctx := context.Background()
	for _, mail := range []string{"a@example.com", "b@example.com"} {
		if err := c.AddUser(ctx, mail, "password1"); err != nil {
			t.Fatal(err)
		}
	}
	m := newModel(ctx, c)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	// press sends keys and waits for what they start, except for blinking.
	press := func(keys ...string) {
		t.Helper()
		for _, k := range keys {
			var msg tea.KeyMsg
			switch k {
			case "enter":
				msg = tea.KeyMsg{Type: tea.KeyEnter}
			case "tab":
				msg = tea.KeyMsg{Type: tea.KeyTab}
			case "down":
				msg = tea.KeyMsg{Type: tea.KeyDown}
			case "esc":
				msg = tea.KeyMsg{Type: tea.KeyEsc}
			case "ctrl+r":
				msg = tea.KeyMsg{Type: tea.KeyCtrlR}
			default:
				msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
			}
			_, cmd := m.Update(msg)
			for range 3 {
				if cmd == nil || m.dialog != nil && m.dialog.input != nil || m.tab == tabSQL && k != "ctrl+r" {
					break
				}
				_, cmd = m.Update(cmd())
			}
		}
	}
	see := func(want ...string) {
		t.Helper()
		v := m.View()
		for _, w := range want {
			if !strings.Contains(v, w) {
				t.Fatalf("no %q on the screen:\n%s", w, v)
			}
		}
		if n := strings.Count(v, "\n") + 1; n > 30 {
			t.Errorf("the screen has %d lines", n)
		}
	}
	press("1")
	see("SQLite", "Users", "update")
	press("2")
	see("a@example.com", "b@example.com", "active")
	press("n", "c@example.com", "enter")
	see("Created c@example.com, password ")
	press("/", "c@", "enter")
	see("c@example.com", "1 users")
	press("b")
	see("Banned c@example.com", "banned")
	press("d", "n")
	see("c@example.com")
	press("d")
	see("cannot be undone")
	press("y")
	see("Deleted c@example.com", "No users")
	press("/", "enter")
	press("esc")
	press("3")
	see(c.cfg.PublishableKey, "sb_secret_")
	if strings.Contains(m.View(), c.cfg.SecretKey) {
		t.Error("the secret key is shown")
	}
	press("s")
	see("Secret key")
	press("4", "select 40 + 2 as answer", "ctrl+r")
	see("answer", "42", "1 row,")
	press("tab")
	see("GET", "auth", "/auth/v1/admin/users")
	press("1", "p", "new-password", "enter")
	see("password new-password")
	if b, _ := os.ReadFile(c.env); !strings.Contains(string(b), "\nDASHBOARD_PASSWORD=new-password\n") || strings.Count(string(b), "DASHBOARD_PASSWORD") != 1 {
		t.Error("the password is not in the file")
	}
}

func TestEnv(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(p, []byte("# A=1\nA=1\nexport B = 2\nAB=3"), 0o640)
	if err := SetEnv(p, [][2]string{{"A", "x"}, {"B", "y"}, {"C", "z"}}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "# A=1\nA=x\nB=y\nAB=3\nC=z\n" {
		t.Errorf("%q", b)
	}
	if i, _ := os.Stat(p); i.Mode().Perm() != 0o640 {
		t.Error("the mode changed")
	}
	for _, v := range []string{"", "a b", "a\nB=2", "$x", "`x`"} {
		if SetEnv(p, [][2]string{{"A", v}}) == nil {
			t.Errorf("accepted %q", v)
		}
	}
}
