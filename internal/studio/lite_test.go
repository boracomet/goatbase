package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"goatbase/internal/config"
	"goatbase/internal/jwt"
	"goatbase/internal/lite"
)

// TestLite walks through the dashboard in SQLite mode.
func TestLite(t *testing.T) {
	for k, v := range map[string]string{"GOATBASE_DB": "sqlite", "JWT_SECRET": "a-test-secret-of-more-than-32-characters", "DASHBOARD_PASSWORD": "x", "GOATBASE_DATA_DIR": t.TempDir(),
		"SITE_URL": "http://localhost:3000", "SMTP_HOST": "", "SNIPPETS_MANAGEMENT_FOLDER": t.TempDir()} {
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
	l, err := lite.New(context.Background(), cfg, v)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s := NewLite(cfg, l, Services{Auth: l.Services().Auth, Storage: l.Services().Storage, Rest: l.Services().Rest})
	call := func(method, path string, form url.Values, want int) string {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		r := httptest.NewRequest(method, base+path, body)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	see := func(got string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(got, p) {
				t.Errorf("no %q in %.2000s", p, got)
			}
		}
	}

	call("POST", "/_/form/table", url.Values{"name": {"notes"}, "rls": {"1"}, "cols": {"0", "1", "2"},
		"c0.name": {"id"}, "c0.type": {"int8"}, "c0.pk": {"1"}, "c0.identity": {"1"},
		"c1.name": {"body"}, "c1.type": {"text"}, "c1.default": {`it's \n`}, "c1.unique": {"1"},
		"c2.name": {"owner"}, "c2.type": {"uuid"}, "c2.null": {"1"}, "c2.ref": {fmt.Sprintf("%d.id", liteID("auth.users"))}, "c2.ondelete": {"cascade"}}, 200)
	id := liteID("notes")
	at := func(form string) string { return fmt.Sprintf(form, id) }
	see(call("GET", at("/editor/%d?view=definition"), nil, 200), "on delete cascade", "notes_body_key", "it&#39;&#39;s \\n")
	call("POST", at("/_/form/row?oid=%d"), url.Values{}, 200)
	see(call("POST", at("/_/form/row?oid=%d"), url.Values{"s:owner": {"value"}, "v:owner": {"nope"}}, 400), "invalid input syntax for type uuid")
	see(call("GET", at("/editor/%d"), nil, 200), "it&#39;s \\n", "data-key")
	if got := call("GET", at("/editor/%d?role=anon"), nil, 200); strings.Contains(got, "data-key") {
		t.Error("anon sees a row without a policy")
	}
	call("GET", at("/editor/%d?role=nobody"), nil, 200)
	call("POST", at("/_/form/policy?table=%d"), url.Values{"name": {"p"}, "command": {"SELECT"}, "behavior": {"permissive"}, "using": {"id = 1"}}, 200)
	see(call("GET", at("/editor/%d?role=anon"), nil, 200), "data-key")
	pol := fmt.Sprintf("/_/form/policy?oid=%d", liteID("notes", "p"))
	see(call("GET", pol, nil, 200), "id = 1")
	call("POST", pol, url.Values{"name": {"p"}, "command": {"SELECT"}, "behavior": {"permissive"}, "using": {"no_column = 1"}}, 400)
	see(call("GET", pol, nil, 200), "id = 1") // the old one is still there

	// What SQLite cannot do is refused instead of ignored.
	see(call("POST", at("/_/form/column?oid=%d&num=2"), url.Values{"cols": {"0"}, "c0.num": {"2"}, "c0.name": {"body"}, "c0.type": {"int4"}, "c0.unique": {"1"}}, 400), "SQLite can rename")
	call("POST", at("/_/form/duplicate-table?oid=%d"), url.Values{"name": {"copy"}, "data": {"1"}}, 200)
	if n := len(s.liteSchema().Tables["copy"].Uniques); n != 2 { // the key and body
		t.Errorf("the copy has %d unique indexes", n)
	}
	if !s.liteSchema().Tables["copy"].RLS {
		t.Error("the copy is open")
	}

	for _, p := range []string{"", "/editor", "/sql/new", "/sql/templates", "/database/schemas", "/database/tables", "/database/tables?schema=auth", at("/database/tables/%d"), "/database/indexes",
		"/database/policies", "/database/settings", "/auth/users", "/storage/files", "/storage/files/policies", "/realtime/inspector", "/realtime/policies", "/settings/general", "/_/panel/connect"} {
		if got := call("GET", p, nil, 200); strings.Contains(got, "ZgotmplZ") {
			t.Errorf("%s: unsafe value in the page", p)
		}
	}
	for _, p := range []string{"/functions", "/integrations", "/database/roles", "/advisors/security", "/storage/s3", "/_/form/function", "/_/panel/advisor"} {
		call("GET", p, nil, http.StatusNotFound)
	}
	for _, tool := range s.aiTools() {
		if strings.HasPrefix(tool.name, "list_") {
			var c aiCall
			c.Function.Name, c.Function.Arguments = tool.name, `{"schemas":["public"]}`
			var out []row
			if err := json.Unmarshal([]byte(s.callTool(context.Background(), c)), &out); err != nil || len(out) == 0 {
				t.Errorf("%s: %v %v", tool.name, out, err)
			}
		}
	}
}
