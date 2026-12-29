package lite

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

func TestAuthBasics(t *testing.T) {
	f := start(t)
	f.want("health", f.do("GET", "/auth/v1/health", "", nil), 200, `{"version":"v2.201.0","name":"GoTrue","description":"GoTrue is a user registration and authentication API"}`)
	r := f.do("GET", "/auth/v1/settings", "", nil)
	if r.get("external.email") != true || r.get("external.google") != false || r.get("mailer_autoconfirm") != true {
		t.Error(r.body)
	}

	r = f.do("POST", "/auth/v1/signup", "", `{"email":"Ann@Example.com","password":"correct horse","data":{"name":"Ann","sub":"x","email_verified":"yes"}}`)
	id := r.str("user.id")
	for path, want := range map[string]any{"token_type": "bearer", "expires_in": 3600.0, "user.email": "ann@example.com", "user.role": "authenticated", "user.aud": "authenticated",
		"user.app_metadata.provider": "email", "user.app_metadata.providers.0": "email", "user.user_metadata.name": "Ann", "user.user_metadata.sub": id,
		"user.user_metadata.email_verified": true, "user.identities.0.id": id, "user.identities.0.identity_data.name": "Ann", "user.is_anonymous": false} {
		if got := r.get(path); got != want {
			t.Errorf("signup %s = %v, want %v", path, got, want)
		}
	}
	token := r.str("access_token")
	claims := gojwt.MapClaims{}
	if _, err := gojwt.ParseWithClaims(token, claims, func(*gojwt.Token) (any, error) { return []byte(secret), nil }); err != nil {
		t.Fatal(err)
	}
	if claims["sub"] != id || claims["aud"] != "authenticated" || claims["role"] != "authenticated" || claims["aal"] != "aal1" || claims["session_id"] == "" {
		t.Errorf("claims %v", claims)
	}
	if strings.Contains(r.body, "$2a$") {
		t.Error("the password hash leaked")
	}

	f.fails("taken", f.do("POST", "/auth/v1/signup", "", `{"email":"ann@example.com","password":"correct horse"}`), 422, "user_already_exists")
	f.fails("weak", f.do("POST", "/auth/v1/signup", "", `{"email":"b@example.com","password":"abc"}`), 422, "weak_password")
	f.fails("no password", f.do("POST", "/auth/v1/signup", "", `{"email":"b@example.com"}`), 400, "validation_failed")
	f.fails("bad mail", f.do("POST", "/auth/v1/signup", "", `{"email":"b@","password":"correct horse"}`), 400, "validation_failed")
	f.fails("bad JSON", f.do("POST", "/auth/v1/signup", "", `{`), 400, "bad_json")
	f.fails("new error format", f.do("POST", "/auth/v1/signup", "", `{"email":"b@example.com"}`, "X-Supabase-Api-Version", "2024-01-01"), 400, "validation_failed")

	r = f.do("POST", "/auth/v1/token?grant_type=password", "", `{"email":"ANN@example.com","password":"correct horse"}`)
	f.want("login", r, 200, "")
	f.fails("wrong password", f.do("POST", "/auth/v1/token?grant_type=password", "", `{"email":"ann@example.com","password":"nope"}`), 400, "invalid_credentials")
	f.fails("unknown", f.do("POST", "/auth/v1/token?grant_type=password", "", `{"email":"zed@example.com","password":"nope"}`), 400, "invalid_credentials")
	f.fails("grant", f.do("POST", "/auth/v1/token?grant_type=magic", "", `{}`), 400, "invalid_credentials")

	f.want("user", f.do("GET", "/auth/v1/user", token, nil), 200, "")
	f.fails("anon key is no user", f.do("GET", "/auth/v1/user", "", nil), 403, "bad_jwt")
	exp := gojwt.MapClaims{"sub": id, "role": "authenticated", "aud": "authenticated", "exp": time.Now().Add(-time.Hour).Unix()}
	f.fails("expired", f.do("GET", "/auth/v1/user", sign(exp, secret), nil), 403, "bad_jwt")
	exp["exp"] = time.Now().Add(time.Hour).Unix()
	f.fails("forged", f.do("GET", "/auth/v1/user", sign(exp, secret+"x"), nil), 403, "bad_jwt")
	none, _ := gojwt.NewWithClaims(gojwt.SigningMethodNone, exp).SignedString(gojwt.UnsafeAllowNoneSignatureType)
	f.fails("alg none", f.do("GET", "/auth/v1/user", none, nil), 403, "bad_jwt")

	for _, p := range []string{"/factors", "/sso", "/passkeys/authentication/options", "/admin/sso/providers"} {
		f.fails(p, f.do("POST", "/auth/v1"+p, f.svc, `{}`), 501, "feature_disabled")
	}
}

func TestAuthRefresh(t *testing.T) {
	f := start(t, "GOTRUE_SECURITY_REFRESH_TOKEN_REUSE_INTERVAL", "0")
	a := f.account("a@example.com")
	refresh := func(token string) reply {
		return f.do("POST", "/auth/v1/token?grant_type=refresh_token", "", map[string]string{"refresh_token": token})
	}
	r1 := refresh(a.refresh)
	f.want("refresh", r1, 200, "")
	if r1.str("refresh_token") == a.refresh {
		t.Error("the token was not rotated")
	}
	if again := refresh(a.refresh); again.str("refresh_token") != r1.str("refresh_token") {
		t.Errorf("a lost answer must be repeated: %s", again.body)
	}
	r2 := refresh(r1.str("refresh_token"))
	f.want("refresh 2", r2, 200, "")
	time.Sleep(5 * time.Millisecond)
	f.fails("stolen", refresh(a.refresh), 400, "refresh_token_already_used")
	f.fails("family revoked", refresh(r2.str("refresh_token")), 400, "refresh_token_already_used")
	f.fails("unknown", refresh(strings.Repeat("a", 24)), 400, "refresh_token_not_found")
	var n int
	_, rows, err := f.s.Query(context.Background(), `select count(*) from "auth.refresh_tokens" where hash = ?`, a.refresh)
	if err != nil || rows[0][0] != int64(0) {
		t.Errorf("plain tokens are stored: %v %v %d", rows, err, n)
	}
}

func TestAuthUserAndLogout(t *testing.T) {
	f := start(t)
	a := f.account("a@example.com")
	f.account("b@example.com")
	login := func(pw string) reply {
		return f.do("POST", "/auth/v1/token?grant_type=password", "", map[string]string{"email": "a@example.com", "password": pw})
	}
	second := login("correct horse")
	r := f.do("PUT", "/auth/v1/user", a.token, `{"data":{"color":"red","name":null},"password":"battery staple"}`)
	if r.code != 200 || r.str("user_metadata.color") != "red" {
		t.Errorf("update: %d %s", r.code, r.body)
	}
	f.fails("other session ended", f.do("GET", "/auth/v1/user", second.str("access_token"), nil), 403, "session_not_found")
	f.fails("old password", login("correct horse"), 400, "invalid_credentials")
	f.fails("same password", f.do("PUT", "/auth/v1/user", a.token, `{"password":"battery staple"}`), 422, "same_password")
	f.fails("app_metadata", f.do("PUT", "/auth/v1/user", a.token, `{"app_metadata":{"admin":true}}`), 403, "not_admin")
	f.fails("taken address", f.do("PUT", "/auth/v1/user", a.token, `{"email":"b@example.com"}`), 422, "email_exists")
	r = f.do("PUT", "/auth/v1/user", a.token, `{"role":"service_role","id":"x","is_anonymous":true}`)
	if r.str("role") != "authenticated" || r.str("id") != a.id {
		t.Errorf("role changed: %s", r.body)
	}

	second = login("battery staple")
	f.want("logout others", f.do("POST", "/auth/v1/logout?scope=others", a.token, nil), 204, "")
	f.fails("others", f.do("GET", "/auth/v1/user", second.str("access_token"), nil), 403, "session_not_found")
	second = login("battery staple")
	f.want("logout local", f.do("POST", "/auth/v1/logout?scope=local", a.token, nil), 204, "")
	f.fails("local", f.do("GET", "/auth/v1/user", a.token, nil), 403, "session_not_found")
	f.want("still in", f.do("GET", "/auth/v1/user", second.str("access_token"), nil), 200, "")
	f.fails("scope", f.do("POST", "/auth/v1/logout?scope=x", second.str("access_token"), nil), 400, "validation_failed")
	f.want("logout", f.do("POST", "/auth/v1/logout", second.str("access_token"), nil), 204, "")
	f.fails("refresh after logout", f.do("POST", "/auth/v1/token?grant_type=refresh_token", "", map[string]string{"refresh_token": second.str("refresh_token")}), 400, "refresh_token_not_found")
}

func TestAuthAnonymous(t *testing.T) {
	f := start(t)
	r := f.do("POST", "/auth/v1/signup", "", `{"data":{"x":1}}`)
	if r.code != 200 || r.get("user.is_anonymous") != true || r.str("user.role") != "authenticated" || r.str("user.email") != "" {
		t.Fatalf("%d %s", r.code, r.body)
	}
	token := r.str("access_token")
	f.fails("password first", f.do("PUT", "/auth/v1/user", token, `{"password":"correct horse"}`), 422, "validation_failed")
	r = f.do("PUT", "/auth/v1/user", token, `{"email":"now@example.com","password":"correct horse"}`)
	if r.get("is_anonymous") != false || r.str("email") != "now@example.com" {
		t.Errorf("%s", r.body)
	}
	f.want("login", f.do("POST", "/auth/v1/token?grant_type=password", "", `{"email":"now@example.com","password":"correct horse"}`), 200, "")

	f = start(t, "ENABLE_ANONYMOUS_USERS", "false")
	f.fails("disabled", f.do("POST", "/auth/v1/signup", "", `{}`), 422, "anonymous_provider_disabled")
	f = start(t, "DISABLE_SIGNUP", "true")
	f.fails("no signup", f.do("POST", "/auth/v1/signup", "", `{"email":"a@example.com","password":"correct horse"}`), 422, "signup_disabled")
}

func TestAuthAdmin(t *testing.T) {
	f := start(t)
	a := f.account("a@example.com")
	f.fails("anon", f.do("GET", "/auth/v1/admin/users", "", nil), 403, "not_admin")
	f.fails("user", f.do("GET", "/auth/v1/admin/users", a.token, nil), 403, "not_admin")
	r := f.do("POST", "/auth/v1/admin/users", f.svc, `{"email":"new@example.com","password":"correct horse","email_confirm":true,"user_metadata":{"n":1},"app_metadata":{"team":"x"}}`)
	id := r.str("id")
	if r.code != 200 || r.str("app_metadata.team") != "x" || r.str("app_metadata.provider") != "email" || r.str("email_confirmed_at") == "" {
		t.Errorf("create: %d %s", r.code, r.body)
	}
	f.fails("twice", f.do("POST", "/auth/v1/admin/users", f.svc, `{"email":"new@example.com"}`), 422, "email_exists")
	r = f.do("GET", "/auth/v1/admin/users?page=1&per_page=1", f.svc, nil)
	if n := len(r.get("users").([]any)); n != 1 || r.header.Get("X-Total-Count") != "2" || !strings.Contains(r.header.Get("Link"), `rel="next"`) {
		t.Errorf("list: %d %v", n, r.header)
	}
	login := func() reply {
		return f.do("POST", "/auth/v1/token?grant_type=password", "", `{"email":"new@example.com","password":"correct horse"}`)
	}
	l := login()
	f.want("ban", f.do("PUT", "/auth/v1/admin/users/"+id, f.svc, `{"ban_duration":"1h"}`), 200, "")
	f.fails("banned login", login(), 400, "user_banned")
	f.fails("banned token", f.do("GET", "/auth/v1/user", l.str("access_token"), nil), 403, "user_banned")
	f.fails("banned refresh", f.do("POST", "/auth/v1/token?grant_type=refresh_token", "", map[string]string{"refresh_token": l.str("refresh_token")}), 400, "user_banned")
	f.want("unban", f.do("PUT", "/auth/v1/admin/users/"+id, f.svc, `{"ban_duration":"none","app_metadata":{"team":null,"a":true}}`), 200, "")
	r = f.do("GET", "/auth/v1/admin/users/"+id, f.svc, nil)
	if r.get("app_metadata.team") != nil || r.get("app_metadata.a") != true || r.get("banned_until") != nil {
		t.Errorf("update: %s", r.body)
	}
	f.want("delete", f.do("DELETE", "/auth/v1/admin/users/"+id, f.svc, nil), 200, `{}`)
	f.fails("gone", f.do("GET", "/auth/v1/admin/users/"+id, f.svc, nil), 404, "user_not_found")
	f.fails("gone token", f.do("GET", "/auth/v1/user", l.str("access_token"), nil), 403, "user_not_found")
	f.want("soft delete", f.do("DELETE", "/auth/v1/admin/users/"+a.id, f.svc, `{"should_soft_delete":true}`), 200, `{}`)
	f.account("a@example.com") // the address is free again

	r = f.do("POST", "/auth/v1/admin/generate_link", f.svc, `{"type":"magiclink","email":"a@example.com"}`)
	f.want("link", r, 200, "")
	u, _ := url.Parse(r.str("action_link"))
	r = f.do("GET", "/auth/v1/verify?"+u.RawQuery, "", nil)
	if r.code != 303 || !strings.HasPrefix(r.header.Get("Location"), "http://localhost:3000#access_token=") {
		t.Errorf("verify: %d %v", r.code, r.header)
	}
	r = f.do("GET", "/auth/v1/verify?"+u.RawQuery, "", nil)
	if !strings.Contains(r.header.Get("Location"), "error_code=otp_expired") {
		t.Errorf("a link works once: %v", r.header)
	}
}

func TestAuthMail(t *testing.T) {
	m := newMailbox(t)
	f := start(t, "ENABLE_EMAIL_AUTOCONFIRM", "false", "SMTP_HOST", "127.0.0.1", "SMTP_PORT", m.port, "SMTP_ADMIN_EMAIL", "auth@example.com",
		"GOTRUE_SMTP_MAX_FREQUENCY", "1ms", "ADDITIONAL_REDIRECT_URLS", "http://app.example.com/**", "GOTRUE_RATE_LIMIT_EMAIL_SENT", "1000")
	signup := func() reply {
		return f.do("POST", "/auth/v1/signup?redirect_to="+url.QueryEscape("http://app.example.com/in"), "", `{"email":"a@example.com","password":"correct horse"}`)
	}
	r := signup()
	if r.code != 200 || r.str("access_token") != "" || r.str("confirmation_sent_at") == "" || m.count() != 1 {
		t.Fatalf("signup: %d %s, %d mails", r.code, r.body, m.count())
	}
	login := func(pw string) reply {
		return f.do("POST", "/auth/v1/token?grant_type=password", "", map[string]string{"email": "a@example.com", "password": pw})
	}
	f.fails("not confirmed", login("correct horse"), 400, "email_not_confirmed")
	r = f.do("GET", m.link(t, 1), "", nil)
	if !strings.HasPrefix(r.header.Get("Location"), "http://app.example.com/in#access_token=") {
		t.Errorf("confirm: %d %v", r.code, r.header)
	}
	f.want("login", login("correct horse"), 200, "")

	// Signing up again must not tell that the address is known.
	r = signup()
	if r.code != 200 || r.str("email") != "a@example.com" || len(r.get("identities").([]any)) != 0 || m.count() != 1 {
		t.Errorf("repeated signup: %d %s", r.code, r.body)
	}
	f.want("recover unknown", f.do("POST", "/auth/v1/recover", "", `{"email":"nobody@example.com"}`), 200, `{}`)
	if m.count() != 1 {
		t.Error("mail to an unknown address")
	}
	time.Sleep(2 * time.Millisecond)
	f.want("recover", f.do("POST", "/auth/v1/recover?redirect_to=http://evil.example.org/", "", `{"email":"a@example.com"}`), 200, `{}`)
	r = f.do("GET", m.link(t, 1), "", nil)
	loc, _ := url.Parse(r.header.Get("Location"))
	if loc.Host != "localhost:3000" {
		t.Errorf("redirect to a foreign site: %v", loc)
	}
	frag, _ := url.ParseQuery(loc.Fragment)
	f.want("new password", f.do("PUT", "/auth/v1/user", frag.Get("access_token"), `{"password":"battery staple"}`), 200, "")
	f.want("login", login("battery staple"), 200, "")

	// PKCE
	verifier := strings.Repeat("v", 50)
	h := sha256.Sum256([]byte(verifier))
	f.want("otp", f.do("POST", "/auth/v1/otp", "", map[string]any{"email": "a@example.com", "code_challenge": base64.RawURLEncoding.EncodeToString(h[:]), "code_challenge_method": "s256"}), 200, `{}`)
	r = f.do("GET", m.link(t, 1), "", nil)
	loc, _ = url.Parse(r.header.Get("Location"))
	code := loc.Query().Get("code")
	if code == "" || strings.Contains(r.header.Get("Location"), "access_token") {
		t.Fatalf("pkce: %v", r.header)
	}
	f.fails("wrong verifier", f.do("POST", "/auth/v1/token?grant_type=pkce", "", map[string]string{"auth_code": code, "code_verifier": strings.Repeat("w", 50)}), 400, "bad_code_verifier")
	r = f.do("POST", "/auth/v1/token?grant_type=pkce", "", map[string]string{"auth_code": code, "code_verifier": verifier})
	f.want("pkce", r, 200, "")
	f.fails("code twice", f.do("POST", "/auth/v1/token?grant_type=pkce", "", map[string]string{"auth_code": code, "code_verifier": verifier}), 404, "flow_state_not_found")

	// A code by mail for a new user, and one that is not to be created.
	f.fails("no signup", f.do("POST", "/auth/v1/otp", "", `{"email":"c@example.com","create_user":false}`), 422, "otp_disabled")
	f.want("otp for a new user", f.do("POST", "/auth/v1/otp", "", `{"email":"c@example.com"}`), 200, `{}`)
	f.fails("wrong code", f.do("POST", "/auth/v1/verify", "", `{"type":"email","email":"c@example.com","token":"000000"}`), 403, "otp_expired")

	// Both addresses confirm a change.
	token := r.str("access_token")
	time.Sleep(2 * time.Millisecond)
	r = f.do("PUT", "/auth/v1/user", token, `{"email":"a2@example.com"}`)
	if r.str("new_email") != "a2@example.com" || r.str("email") != "a@example.com" {
		t.Errorf("email change: %s", r.body)
	}
	one, two := m.link(t, 1), m.link(t, 2)
	r = f.do("GET", one, "", nil)
	if !strings.Contains(r.header.Get("Location"), "message=Confirmation") {
		t.Errorf("first confirmation: %v", r.header)
	}
	r = f.do("GET", two, "", nil)
	if !strings.Contains(r.header.Get("Location"), "access_token=") {
		t.Errorf("second confirmation: %v", r.header)
	}
	if r = f.do("GET", "/auth/v1/user", token, nil); r.str("email") != "a2@example.com" {
		t.Errorf("changed: %s", r.body)
	}

	f = start(t, "ENABLE_EMAIL_AUTOCONFIRM", "false")
	f.fails("no SMTP", signupPlain(f), 500, "unexpected_failure")
	if _, rows, _ := f.s.Query(context.Background(), `select 1 from "auth.users"`); len(rows) != 0 {
		t.Error("the user was created without a mail")
	}
}

func signupPlain(f *fixture) reply {
	return f.do("POST", "/auth/v1/signup", "", `{"email":"a@example.com","password":"correct horse"}`)
}
