package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

func menu(title string, items ...string) MenuGroup {
	g := MenuGroup{Title: title}
	for i := 0; i+1 < len(items); i += 2 {
		h := items[i+1]
		ext := strings.HasPrefix(h, "!")
		g.Items = append(g.Items, MenuItem{Name: items[i], Href: base + strings.TrimPrefix(h, "!"), External: ext, Beta: ext && items[i] == "Vault"})
	}
	return g
}

func (s *Studio) serviceRoutes(p *gin.RouterGroup) {
	page := func(path, name, title, section string, m []MenuGroup, load loader) {
		p.GET(path, func(c *gin.Context) {
			pg := &Page{Title: title, Section: section, Rail: section, Menu: cloneMenu(m)}
			d, err := load(c, pg)
			if errors.Is(err, errNotFound) {
				c.Status(http.StatusNotFound)
				s.render(c, "notfound", &Page{Title: "Page not found", Rail: section})
				return
			}
			if err != nil {
				s.fail(c, pg, err)
				return
			}
			if d == nil {
				return
			}
			d["view"] = name
			pg.Data = d
			s.render(c, "services", pg)
		})
	}
	auth := []MenuGroup{menu("Manage", "Users", "/auth/users"), menu("Configuration", "Policies", "!/database/policies")}
	page("/auth/users", "users", "Users", "Authentication", auth, s.loadUsers)
	files := []MenuGroup{menu("Manage", "Files", "/storage/files")}
	page("/storage/files", "buckets", "Files", "Storage", files, s.loadBuckets)
	page("/storage/files/policies", "storage-policies", "Files", "Storage", files, s.loadStoragePolicies)
	page("/storage/files/settings", "storage-settings", "Files", "Storage", files, static(nil))
	page("/storage/files/buckets/:id", "bucket", "Files", "Storage", files, s.loadBucket)
	if s.lite == nil {
		s.functionPages(p, page)
		page("/storage/s3", "s3", "S3 Configuration", "Storage", files, func(*gin.Context, *Page) (row, error) {
			return row{"endpoint": s.cfg.PublicURL + "/storage/v1/s3", "region": s.cfg.Region, "key": s.cfg.S3AccessKey, "secret": s.cfg.S3SecretKey}, nil
		})
	}
	rt := []MenuGroup{menu("Tools", "Inspector", "/realtime/inspector"), menu("Configuration", "Policies", "/realtime/policies")}
	page("/realtime/inspector", "inspector", "Realtime Inspector", "Realtime", rt, func(*gin.Context, *Page) (row, error) {
		return row{"key": s.cfg.AnonKey, "service": s.cfg.ServiceKey}, nil
	})
	page("/realtime/policies", "realtime-policies", "Policies", "Realtime", rt, func(c *gin.Context, p *Page) (row, error) {
		t, err := s.tablePolicies(c, "realtime", "messages")
		return row{"t": t}, err
	})
	page("/realtime/settings", "realtime-settings", "Realtime Settings", "Realtime", rt, static(nil))
	for from, to := range map[string]string{"/auth": "/auth/users", "/auth/overview": "/auth/users", "/storage": "/storage/files", "/storage/buckets": "/storage/files", "/realtime": "/realtime/inspector"} {
		p.GET(from, func(c *gin.Context) { c.Redirect(http.StatusTemporaryRedirect, base+to) })
	}
	p.Any("/_/api/storage/*path", func(c *gin.Context) {
		r := c.Request.Clone(c)
		r.URL.Path, r.URL.RawPath = c.Param("path"), ""
		if raw := c.Request.URL.RawPath; raw != "" {
			r.URL.RawPath = strings.TrimPrefix(raw, base+"/_/api/storage")
		}
		r.Header.Del("Cookie")
		r.Header.Set("Authorization", "Bearer "+s.cfg.ServiceKey)
		r.Header.Set("apikey", s.cfg.ServiceKey)
		// Uploaded HTML must never run as the dashboard.
		c.Header("Content-Security-Policy", "default-src 'none'; media-src 'self'; style-src 'unsafe-inline'; sandbox")
		c.Header("X-Content-Type-Options", "nosniff")
		s.svc.Storage.ServeHTTP(c.Writer, r)
	})
}

func (s *Studio) functionPages(p *gin.RouterGroup, page func(path, name, title, section string, m []MenuGroup, load loader)) {
	fn := []MenuGroup{menu("Manage", "Functions", "/functions", "Secrets", "/functions/secrets")}
	page("/functions", "functions", "Edge Functions", "Edge Functions", fn, s.loadFunctions)
	page("/functions/secrets", "secrets", "Edge Function Secrets", "Edge Functions", fn, static(row{"rows": functionSecrets}))
	page("/functions/new", "function-new", "Create new edge function", "Edge Functions", fn, func(*gin.Context, *Page) (row, error) {
		return row{"templates": functionTemplates, "sql": functionTemplates[0].Content}, nil
	})
	page("/functions/:name", "function", "Edge Functions", "Edge Functions", fn, s.loadFunction)
	p.POST("/_/deploy", func(c *gin.Context) {
		r, err := s.deployFunction(c)
		reply(c, r, err)
	})
}

type loader = func(*gin.Context, *Page) (row, error)

// pick chooses how a screen loads its data.
func (s *Studio) pick(postgres, sqlite loader) loader {
	if s.lite != nil {
		return sqlite
	}
	return postgres
}

func static(d row) func(*gin.Context, *Page) (row, error) {
	return func(*gin.Context, *Page) (row, error) {
		x := row{}
		for k, v := range d {
			x[k] = v
		}
		return x, nil
	}
}

func cloneMenu(m []MenuGroup) []MenuGroup {
	out := slices.Clone(m)
	for i := range out {
		out[i].Items = slices.Clone(out[i].Items)
	}
	return out
}

// answer collects a service's response in memory.
type answer struct {
	h    http.Header
	code int
	b    bytes.Buffer
}

func (a *answer) Header() http.Header         { return a.h }
func (a *answer) Write(b []byte) (int, error) { return a.b.Write(b) }
func (a *answer) WriteHeader(c int) {
	if a.code == 0 {
		a.code = c
	}
}

// call sends an in-process request with the service key.
func (s *Studio) call(ctx context.Context, h http.Handler, method, path string, body, out any) error {
	if h == nil {
		return errors.New("The service is not enabled.")
	}
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, path, rd)
	if err != nil {
		return err
	}
	r.RequestURI, r.Host, r.RemoteAddr = path, "localhost", "127.0.0.1:0"
	r.Header.Set("Authorization", "Bearer "+s.cfg.ServiceKey)
	r.Header.Set("apikey", s.cfg.ServiceKey)
	r.Header.Set("Content-Type", "application/json")
	a := &answer{h: http.Header{}}
	h.ServeHTTP(a, r)
	if a.code >= 400 {
		var e struct{ Msg, Message, Error string }
		json.Unmarshal(a.b.Bytes(), &e)
		for _, m := range []string{e.Msg, e.Message, e.Error} {
			if m != "" {
				return errors.New(m)
			}
		}
		return fmt.Errorf("the service answered %d", a.code)
	}
	if out != nil {
		return json.Unmarshal(a.b.Bytes(), out)
	}
	return nil
}

// ---- users

const sqlUsers = `select u.id::text as id, coalesce(u.email,'') as email, coalesce(u.phone,'') as phone, u.raw_user_meta_data as meta, u.created_at, u.last_sign_in_at, u.is_anonymous as anonymous,
 coalesce(u.banned_until > now(), false) as banned, u.confirmed_at is not null as confirmed,
 coalesce((select array_agg(distinct i.provider order by i.provider) from auth.identities i where i.user_id=u.id), '{}') as providers
 from auth.users u`

func stamp(v any) string {
	if t, ok := v.(time.Time); ok {
		return t.Format("Mon 02 Jan 2006 15:04:05 GMT-0700")
	}
	return "-"
}

func displayName(meta any) string {
	m, _ := meta.(map[string]any)
	for _, k := range []string{"display_name", "displayName", "full_name", "fullName", "name", "user_name", "username"} {
		if v, _ := m[k].(string); v != "" {
			return v
		}
	}
	return "-"
}

func (s *Studio) loadUsers(c *gin.Context, p *Page) (row, error) {
	where, args, q, by := " where true", []any{}, strings.TrimSpace(c.Query("q")), c.DefaultQuery("by", "email")
	page, _ := strconv.Atoi(c.Query("page"))
	page = max(page, 1)
	if s.lite != nil {
		r, n, err := s.liteUsers(c, q, by, page)
		return userList(c, r, n, q, by, page), err
	}
	if q != "" {
		args = append(args, q)
		switch by {
		case "id":
			where += " and u.id::text = $1"
		case "phone":
			where += " and u.phone like $1 || '%'"
		case "name":
			where += " and (u.raw_user_meta_data->>'full_name' ilike '%'||$1||'%' or u.raw_user_meta_data->>'name' ilike '%'||$1||'%' or u.raw_user_meta_data->>'display_name' ilike '%'||$1||'%')"
		default:
			by = "email"
			where += " and u.email ilike '%'||$1||'%'"
		}
	}
	switch c.Query("type") {
	case "verified":
		where += " and u.confirmed_at is not null"
	case "unverified":
		where += " and u.confirmed_at is null"
	case "anonymous":
		where += " and u.is_anonymous"
	}
	order := map[string]string{"created": "u.created_at desc nulls last", "signin": "u.last_sign_in_at desc nulls last"}[c.Query("sort")]
	if order == "" {
		order = "u.id"
	}
	r, err := s.rows(c, sqlUsers+where+" order by "+order+fmt.Sprintf(" limit 51 offset %d", (page-1)*50), args...)
	if err != nil {
		return nil, err
	}
	n, err := s.one(c, "select count(*) as n from auth.users u"+where, args...)
	if err != nil {
		return nil, err
	}
	return userList(c, r, n["n"], q, by, page), nil
}

// userList prepares up to 51 users for the table.
func userList(c *gin.Context, r []row, total any, q, by string, page int) row {
	more := len(r) > 50
	if more {
		r = r[:50]
	}
	for _, u := range r {
		u["name"], u["created"], u["signin"], u["pv"] = displayName(u["meta"]), stamp(u["created_at"]), stamp(u["last_sign_in_at"]), providerNames(u["providers"])
		u["kind"] = providerKind(strs(u["providers"]))
		if u["anonymous"] == true {
			u["pv"], u["kind"] = "-", "Anonymous"
		}
	}
	return row{"rows": r, "total": total, "q": q, "by": by, "page": page, "more": more, "type": c.Query("type"), "sort": c.Query("sort")}
}

func providerNames(v any) string {
	var o []string
	for _, p := range strs(v) {
		if p != "" {
			o = append(o, strings.ToUpper(p[:1])+p[1:])
		}
	}
	if o == nil {
		return "-"
	}
	return strings.Join(o, ", ")
}

func providerKind(p []string) string {
	switch {
	case len(p) == 0:
		return "-"
	case p[0] == "email", p[0] == "phone":
		return strings.ToUpper(p[0][:1]) + p[0][1:]
	case strings.HasPrefix(p[0], "sso:"):
		return "SAML"
	}
	return "Social"
}

func (s *Studio) userForm(c *gin.Context) (*Form, error) {
	return &Form{Title: "Create a new user", Submit: "Create user", Dialog: true, Fields: []Field{
		{Name: "email", Label: "Email address", Type: "email", Placeholder: "user@example.com", Required: true},
		{Name: "password", Label: "User Password", Type: "password", Placeholder: "••••••••", Required: true}, separator,
		{Name: "confirm", Label: "Auto Confirm User?", Type: "switch", On: true, Desc: "A confirmation email will not be sent when creating a user via this form."}}}, nil
}

func (s *Studio) createUser(c *gin.Context) (result, error) {
	in := row{"email": c.PostForm("email"), "password": c.PostForm("password"), "email_confirm": c.PostForm("confirm") != ""}
	return done("Successfully created user: " + c.PostForm("email")), s.call(c, s.svc.Auth, "POST", "/admin/users", in, nil)
}

func (s *Studio) inviteForm(c *gin.Context) (*Form, error) {
	return &Form{Title: "Invite a new user", Submit: "Invite user", Dialog: true, Fields: []Field{{Name: "email", Label: "User email", Type: "email", Placeholder: "User email", Required: true}}}, nil
}

func (s *Studio) inviteUser(c *gin.Context) (result, error) {
	return done("Sent invite email to " + c.PostForm("email")), s.call(c, s.svc.Auth, "POST", "/invite", row{"email": c.PostForm("email")}, nil)
}

func (s *Studio) viewUser(c *gin.Context) (*Form, error) {
	if s.lite != nil {
		u, err := s.liteUser(c, c.Query("id"))
		if err != nil {
			return nil, err
		}
		return userSheet(c, u)
	}
	u, err := s.one(c, `select to_jsonb(u) - array['encrypted_password','confirmation_token','recovery_token','email_change_token_new','email_change_token_current','phone_change_token','reauthentication_token','instance_id'] as j,
 u.id::text as id, coalesce(u.email,'') as email, coalesce(u.phone,'') as phone, u.raw_user_meta_data as meta, u.created_at, u.updated_at, u.invited_at, u.confirmation_sent_at, u.confirmed_at, u.last_sign_in_at, coalesce(u.is_sso_user,false) as sso,
 coalesce(u.banned_until > now(), false) as banned, (select count(*) from auth.mfa_factors f where f.user_id=u.id)::int as factors, (select count(*) from auth.sessions f where f.user_id=u.id)::int as sessions,
 (select array_agg(i.provider order by i.provider) from auth.identities i where i.user_id=u.id) as providers
 from auth.users u where u.id::text=$1`, c.Query("id"))
	if err != nil {
		return nil, err
	}
	return userSheet(c, u)
}

func userSheet(c *gin.Context, u row) (*Form, error) {
	j, err := json.MarshalIndent(u["j"], "", "  ")
	u["json"], u["name"], u["pv"] = string(j), displayName(u["meta"]), providerNames(u["providers"])
	u["times"] = [][2]string{{"Created at", stamp(u["created_at"])}, {"Updated at", stamp(u["updated_at"])}, {"Invited at", stamp(u["invited_at"])}, {"Confirmation sent at", stamp(u["confirmation_sent_at"])}, {"Confirmed at", stamp(u["confirmed_at"])}, {"Last signed in", stamp(u["last_sign_in_at"])}}
	return &Form{Title: "User " + c.Query("id"), Width: "w-full max-w-lg", User: u}, err
}

func (s *Studio) userAction(c *gin.Context) (result, error) {
	var u row
	var err error
	if s.lite != nil {
		u, err = s.liteUser(c, c.Query("id"))
	} else {
		u, err = s.one(c, `select id::text as id, coalesce(email,'') as email, coalesce(phone,'') as phone from auth.users where id::text=$1`, c.Query("id"))
	}
	if err != nil {
		return nil, err
	}
	id, email := u["id"].(string), u["email"].(string)
	switch c.Query("do") {
	case "delete":
		return done("User deleted"), s.call(c, s.svc.Auth, "DELETE", "/admin/users/"+id, row{}, nil)
	case "ban", "unban":
		d := "none"
		if c.Query("do") == "ban" {
			d = "876000h"
		}
		return done("User updated"), s.call(c, s.svc.Auth, "PUT", "/admin/users/"+id, row{"ban_duration": d}, nil)
	case "recover":
		return done("Sent password recovery to " + email), s.call(c, s.svc.Auth, "POST", "/recover", row{"email": email}, nil)
	case "magiclink":
		return done("Sent magic link to " + email), s.call(c, s.svc.Auth, "POST", "/otp", row{"email": email, "create_user": false}, nil)
	case "otp":
		return done("Sent OTP to " + u["phone"].(string)), s.call(c, s.svc.Auth, "POST", "/otp", row{"phone": u["phone"], "create_user": false}, nil)
	case "signout":
		return done("The user's sessions were ended"), s.exec(c, "delete from auth.sessions where user_id="+literal(id))
	case "unfactor":
		return done("The user's factors were removed"), s.exec(c, "delete from auth.mfa_factors where user_id="+literal(id))
	}
	return nil, errors.New("unknown operation")
}

// ---- storage

func size(n int64) string {
	u := []string{"bytes", "KB", "MB", "GB", "TB"}
	f, i := float64(n), 0
	for f >= 1024 && i < len(u)-1 {
		f, i = f/1024, i+1
	}
	return strings.TrimSuffix(strings.TrimRight(strconv.FormatFloat(f, 'f', 2, 64), "0"), ".") + " " + u[i]
}

func (s *Studio) loadBuckets(c *gin.Context, p *Page) (row, error) {
	r, err := s.buckets(c, "")
	if err != nil {
		return nil, err
	}
	pol, err := s.storagePolicies(c)
	if err != nil {
		return nil, err
	}
	for _, b := range r {
		b["limit"] = "Unset (" + size(s.cfg.FileSizeLimit) + ")"
		if n, ok := b["lim"].(int64); ok {
			b["limit"] = size(n)
		}
		b["mimes"] = strings.Join(strs(b["mime"]), ", ")
		b["policies"] = len(pol[b["id"].(string)])
	}
	return row{"rows": r}, nil
}

// buckets lists all buckets, or finds the one with an id.
func (s *Studio) buckets(c *gin.Context, id string) (r []row, err error) {
	if s.lite != nil {
		r, err = s.liteBuckets(c, id)
	} else {
		r, err = s.rows(c, `select id, name, public, file_size_limit as lim, allowed_mime_types as mime from storage.buckets where $1 in ('', id) order by lower(name)`, id)
	}
	if err == nil && id != "" && len(r) == 0 {
		err = errNotFound
	}
	return r, err
}

var bucketRef = regexp.MustCompile(`bucket_id = '((?:[^']|'')*)'`)

// storagePolicies groups the policies on storage.objects by the bucket they name.
func (s *Studio) storagePolicies(c *gin.Context) (map[string][]row, error) {
	t, err := s.tablePolicies(c, "storage", "objects")
	if err != nil {
		return nil, err
	}
	r, _ := t["policies"].([]row)
	out := map[string][]row{}
	for _, x := range r {
		m := bucketRef.FindStringSubmatch(text(x["using"]) + " " + text(x["check"]))
		b := ""
		if m != nil {
			b = strings.ReplaceAll(m[1], "''", "'")
		}
		out[b] = append(out[b], x)
	}
	return out, nil
}

func (s *Studio) tablePolicies(c *gin.Context, schema, name string) (row, error) {
	if s.lite != nil {
		t := schema + "." + name
		return row{"oid": liteID(t), "name": name, "rls": true, "policies": s.litePoliciesOf(t)}, nil
	}
	t, err := s.one(c, `select c.oid::int8 as oid, c.relname::text as name, c.relrowsecurity as rls from pg_class c where c.oid=to_regclass($1)`, ident(schema, name))
	if err != nil {
		return nil, err
	}
	t["policies"], err = s.rows(c, sqlPolicies+` where p.polrelid=$1 order by polname`, t["oid"])
	return t, err
}

func (s *Studio) loadStoragePolicies(c *gin.Context, p *Page) (row, error) {
	b, err := s.buckets(c, "")
	if err != nil {
		return nil, err
	}
	pol, err := s.storagePolicies(c)
	if err != nil {
		return nil, err
	}
	obj, err := s.tablePolicies(c, "storage", "objects")
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, x := range b {
		known[x["id"].(string)] = true
		x["policies"], x["oid"] = pol[x["id"].(string)], obj["oid"]
		x["start"] = url.QueryEscape("bucket_id = " + literal(x["id"].(string)))
	}
	var other []row
	for k, v := range pol {
		if !known[k] {
			other = append(other, v...)
		}
	}
	bk, err := s.tablePolicies(c, "storage", "buckets")
	return row{"rows": b, "schema": []row{{"title": "Other policies under storage.objects", "oid": obj["oid"], "policies": other}, {"title": "Policies under storage.buckets", "oid": bk["oid"], "policies": bk["policies"]}}}, err
}

func (s *Studio) loadBucket(c *gin.Context, p *Page) (row, error) {
	r, err := s.buckets(c, c.Param("id"))
	if err != nil {
		return nil, err
	}
	b := r[0]
	b["url"] = s.cfg.PublicURL + "/storage/v1/object/public/" + url.PathEscape(b["id"].(string))
	return row{"b": b}, nil
}

func (s *Studio) bucketForm(c *gin.Context) (*Form, error) {
	f, b := &Form{Title: "Create file bucket", Submit: "Create", Dialog: true}, row{}
	if id := c.Query("id"); id != "" {
		r, err := s.buckets(c, id)
		if err != nil {
			return nil, err
		}
		b = r[0]
		f.Title, f.Submit = "Edit bucket \""+id+"\"", "Save"
	}
	lim := ""
	if n, ok := b["lim"].(int64); ok {
		lim = strconv.FormatInt(n, 10)
	}
	f.Fields = []Field{{Name: "name", Label: "Bucket name", Desc: "Cannot be changed after creation", Placeholder: "Enter bucket name", Required: true, Value: text(b["id"]), ReadOnly: b["id"] != nil}, separator,
		{Name: "public", Label: "Public bucket", Type: "switch", On: b["public"] == true, Desc: "Allow anyone to read objects without authorization"}, separator,
		{Name: "limit", Label: "Restrict file size", Value: lim, Placeholder: "No limit", Desc: "Largest file in bytes, or with a unit such as 5 MB. The limit for all buckets is " + size(s.cfg.FileSizeLimit) + "."}, separator,
		{Name: "mime", Label: "Restrict MIME types", Value: strings.Join(strs(b["mime"]), ", "), Placeholder: "image/jpeg, image/png, audio/*", Desc: "Separate types with a comma. Leave it empty to allow every type."}}
	return f, nil
}

var sizePattern = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*(bytes|b|kb|mb|gb|)\s*$`)

func (s *Studio) saveBucket(c *gin.Context) (result, error) {
	in := row{"public": c.PostForm("public") != "", "file_size_limit": nil, "allowed_mime_types": nil}
	if v := strings.TrimSpace(c.PostForm("limit")); v != "" {
		m := sizePattern.FindStringSubmatch(v)
		if m == nil {
			return nil, errors.New("Write the size as a number of bytes, or for example 5 MB.")
		}
		n, _ := strconv.ParseFloat(m[1], 64)
		n *= map[string]float64{"kb": 1 << 10, "mb": 1 << 20, "gb": 1 << 30}[strings.ToLower(m[2])] + map[bool]float64{true: 1}[len(m[2]) < 2 || strings.EqualFold(m[2], "bytes")]
		in["file_size_limit"] = int64(n)
	}
	var mime []string
	for _, x := range strings.Split(c.PostForm("mime"), ",") {
		if x = strings.TrimSpace(x); x != "" {
			mime = append(mime, x)
		}
	}
	if mime != nil {
		in["allowed_mime_types"] = mime
	}
	name := c.PostForm("name")
	if id := c.Query("id"); id != "" {
		return done("Successfully updated bucket \"" + id + "\""), s.call(c, s.svc.Storage, "PUT", "/bucket/"+url.PathEscape(id), in, nil)
	}
	in["id"], in["name"] = name, name
	return done("Successfully created bucket " + name), s.call(c, s.svc.Storage, "POST", "/bucket", in, nil)
}

func (s *Studio) bucketAction(c *gin.Context) (result, error) {
	id := url.PathEscape(c.Query("id"))
	if err := s.call(c, s.svc.Storage, "POST", "/bucket/"+id+"/empty", row{}, nil); err != nil {
		return nil, err
	}
	if c.Query("do") == "empty" {
		return done("Successfully emptied bucket"), nil
	}
	// Emptying may finish in the background, so give it a moment.
	var err error
	for range 20 {
		if err = s.call(c, s.svc.Storage, "DELETE", "/bucket/"+id, nil, nil); err == nil {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	return result{"message": "Successfully deleted bucket", "redirect": base + "/storage/files"}, err
}

// ---- edge functions: folders with an index file, as in volumes/functions

var functionName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,63}$`)

func (s *Studio) functionFiles(name string) ([]row, time.Time, error) {
	if !functionName.MatchString(name) {
		return nil, time.Time{}, errNotFound
	}
	dir := filepath.Join(s.cfg.FunctionsDir, name)
	var out []row
	var last time.Time
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() || len(out) >= 200 {
			return err
		}
		i, err := d.Info()
		if err != nil {
			return err
		}
		if i.ModTime().After(last) {
			last = i.ModTime()
		}
		rel, _ := filepath.Rel(dir, p)
		x := row{"name": filepath.ToSlash(rel), "size": i.Size(), "content": ""}
		if i.Size() < 1<<20 {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			x["content"] = string(b)
		}
		out = append(out, x)
		return nil
	})
	if err != nil || len(out) == 0 {
		return nil, last, errNotFound
	}
	return out, last, nil
}

func ago(t time.Time) string {
	d := time.Since(t)
	for _, u := range []struct {
		n    string
		size time.Duration
	}{{"day", 24 * time.Hour}, {"hour", time.Hour}, {"minute", time.Minute}} {
		if n := int(d / u.size); n == 1 {
			return "1 " + u.n + " ago"
		} else if n > 1 {
			return fmt.Sprintf("%d %ss ago", n, u.n)
		}
	}
	return "a few seconds ago"
}

func (s *Studio) functionNames() (out []string) {
	e, _ := os.ReadDir(s.cfg.FunctionsDir)
	for _, d := range e {
		if n := d.Name(); d.IsDir() && n != "main" && !strings.HasPrefix(n, "_") && !strings.HasPrefix(n, ".") {
			out = append(out, n)
		}
	}
	return
}

func (s *Studio) loadFunctions(c *gin.Context, p *Page) (row, error) {
	var r []row
	for _, n := range s.functionNames() {
		if _, t, err := s.functionFiles(n); err == nil {
			r = append(r, row{"name": n, "url": s.cfg.PublicURL + "/functions/v1/" + n, "updated": ago(t)})
		}
	}
	return row{"rows": r, "off": s.cfg.FunctionsURL == ""}, nil
}

func (s *Studio) loadFunction(c *gin.Context, p *Page) (row, error) {
	n := c.Param("name")
	f, t, err := s.functionFiles(n)
	if err != nil {
		return nil, err
	}
	p.Title = n
	return row{"name": n, "files": f, "updated": ago(t), "url": s.cfg.PublicURL + "/functions/v1/" + n, "off": s.cfg.FunctionsURL == "", "key": s.cfg.AnonKey}, nil
}

func (s *Studio) deployFunction(c *gin.Context) (result, error) {
	var in struct {
		Name  string
		New   bool
		Files []struct{ Name, Content string }
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		return nil, err
	}
	if !functionName.MatchString(in.Name) || in.Name == "main" {
		return nil, errors.New("Use letters, numbers, - and _ in the name of the function.")
	}
	if err := os.MkdirAll(s.cfg.FunctionsDir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(s.cfg.FunctionsDir) // paths cannot leave the folder
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if _, err := root.Stat(in.Name); err == nil && in.New {
		return nil, fmt.Errorf("A function named %q exists already.", in.Name)
	}
	for _, f := range in.Files {
		p := in.Name + "/" + f.Name
		if !filepath.IsLocal(f.Name) || strings.Contains(f.Name, `\`) || strings.Contains("/"+f.Name+"/", "/../") {
			return nil, fmt.Errorf("%q is not a file name.", f.Name)
		}
		if err := root.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		if err := root.WriteFile(p, []byte(f.Content), 0o644); err != nil {
			return nil, err
		}
	}
	return result{"message": "Successfully deployed edge function", "redirect": base + "/functions/" + in.Name}, nil
}

func (s *Studio) deleteFunction(c *gin.Context) (result, error) {
	n := c.Query("name")
	if _, _, err := s.functionFiles(n); err != nil || n == "main" {
		return nil, errNotFound
	}
	return result{"message": "Successfully deleted edge function", "redirect": base + "/functions"}, os.RemoveAll(filepath.Join(s.cfg.FunctionsDir, n))
}

var functionSecrets = []row{
	{"name": "SUPABASE_URL", "text": "The API gateway for your project."},
	{"name": "SUPABASE_DB_URL", "text": "The direct PostgreSQL connection URL. Should not be shared with anyone, only use it on the server."},
	{"name": "SUPABASE_PUBLISHABLE_KEYS", "text": "JSON dictionary of publishable API keys. Safe to use in a browser if RLS is enabled."},
	{"name": "SUPABASE_SECRET_KEYS", "text": "JSON dictionary of secret API keys. Should never be exposed to a browser."},
	{"name": "SUPABASE_ANON_KEY", "old": true, "text": "Legacy anonymous key. Use SUPABASE_PUBLISHABLE_KEYS issued through JWT Signing Keys instead."},
	{"name": "SUPABASE_SERVICE_ROLE_KEY", "old": true, "text": "Legacy service role key. Use SUPABASE_SECRET_KEYS issued through JWT Signing Keys instead."},
	{"name": "SUPABASE_JWKS", "text": "JSON Web Key Set used to verify JWTs issued by your project's auth server."},
}
