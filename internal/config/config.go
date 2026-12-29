// Package config reads the same .env file and variables as the official
// Supabase Docker setup, so an existing .env works unchanged.
package config

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Listen string // address of the gateway, ":8000"
	SQLite bool   // GOATBASE_DB=sqlite: one database file instead of PostgreSQL

	DBHost, DBPort, DBName, DBPassword string

	JWTSecret, JWTKeys, JWTJWKS   string
	JWTExpiry                     int
	AnonKey, ServiceKey           string
	PublishableKey, SecretKey     string // opaque sb_ keys
	AnonKeyAsym, ServiceKeyAsym   string
	DashboardUser, DashboardPass  string
	PublicURL, ExternalURL        string
	SiteURL                       string
	Schemas                       []string // exposed to the REST API
	ExtraSearchPath               []string
	MaxRows                       int
	OrgName, ProjectName          string
	DataDir                       string // storage objects, snippets
	StorageDir, SnippetsDir       string
	FunctionsDir, FunctionsURL    string // FunctionsURL: edge-runtime, "" = off
	S3AccessKey, S3SecretKey      string
	Region, StorageTenant         string
	FileSizeLimit                 int64
	StorageBackend, StorageBucket string // "file" or "s3"
	S3Endpoint, S3Key, S3Secret   string
	S3ForcePathStyle, ImgAutoWebP bool
	OpenAIKey                     string
	OpenAIURL, OpenAIModel        string
	LogSize                       int // requests kept for the log screens, 0 = off
	MetaCryptoKey                 string
}

// Load reads path (if it exists) into the environment; variables that are
// already set win, like with Docker Compose.
func Load(path string) (*Config, error) {
	if err := loadEnvFile(path); err != nil {
		return nil, err
	}
	c := &Config{
		Listen:           env("GOATBASE_LISTEN", ":"+env("API_GW_HTTP_PORT", env("KONG_HTTP_PORT", "8000"))),
		SQLite:           env("GOATBASE_DB", "postgres") == "sqlite",
		DBHost:           env("POSTGRES_HOST", "localhost"),
		DBPort:           env("POSTGRES_PORT", "5432"),
		DBName:           env("POSTGRES_DB", "postgres"),
		DBPassword:       env("POSTGRES_PASSWORD", ""),
		JWTSecret:        env("JWT_SECRET", ""),
		JWTKeys:          env("JWT_KEYS", ""),
		JWTJWKS:          env("JWT_JWKS", ""),
		JWTExpiry:        envInt("JWT_EXPIRY", 3600),
		AnonKey:          env("ANON_KEY", ""),
		ServiceKey:       env("SERVICE_ROLE_KEY", ""),
		PublishableKey:   renamed("PUBLISHABLE_KEY", ""),
		SecretKey:        renamed("SECRET_KEY", ""),
		AnonKeyAsym:      env("ANON_KEY_ASYMMETRIC", ""),
		ServiceKeyAsym:   env("SERVICE_ROLE_KEY_ASYMMETRIC", ""),
		DashboardUser:    env("DASHBOARD_USERNAME", "goatbase"),
		DashboardPass:    env("DASHBOARD_PASSWORD", ""),
		PublicURL:        strings.TrimRight(renamed("PUBLIC_URL", "http://localhost:8000"), "/"),
		SiteURL:          env("SITE_URL", "http://localhost:3000"),
		Schemas:          list(env("PGRST_DB_SCHEMAS", "public,graphql_public")),
		ExtraSearchPath:  list(env("PGRST_DB_EXTRA_SEARCH_PATH", "public")),
		MaxRows:          envInt("PGRST_DB_MAX_ROWS", 1000),
		OrgName:          env("STUDIO_DEFAULT_ORGANIZATION", "Default Organization"),
		ProjectName:      env("STUDIO_DEFAULT_PROJECT", "Default Project"),
		DataDir:          env("GOATBASE_DATA_DIR", "./data"),
		FunctionsURL:     env("GOATBASE_FUNCTIONS_URL", ""),
		S3AccessKey:      env("S3_PROTOCOL_ACCESS_KEY_ID", ""),
		S3SecretKey:      env("S3_PROTOCOL_ACCESS_KEY_SECRET", ""),
		Region:           env("REGION", "local"),
		StorageTenant:    env("STORAGE_TENANT_ID", "stub"),
		FileSizeLimit:    int64(envInt("FILE_SIZE_LIMIT", 52428800)),
		StorageBackend:   env("STORAGE_BACKEND", "file"),
		StorageBucket:    env("GLOBAL_S3_BUCKET", "stub"),
		S3Endpoint:       env("GLOBAL_S3_ENDPOINT", ""),
		S3Key:            env("AWS_ACCESS_KEY_ID", ""),
		S3Secret:         env("AWS_SECRET_ACCESS_KEY", ""),
		S3ForcePathStyle: env("GLOBAL_S3_FORCE_PATH_STYLE", "false") == "true",
		ImgAutoWebP:      env("IMGPROXY_AUTO_WEBP", "true") == "true",
		OpenAIKey:        env("OPENAI_API_KEY", ""),
		OpenAIURL:        env("OPENAI_BASE_URL", "https://api.openai.com/v1"),
		OpenAIModel:      env("OPENAI_MODEL", "gpt-6-luna"),
		LogSize:          envInt("GOATBASE_LOGS", 5000),
		MetaCryptoKey:    env("PG_META_CRYPTO_KEY", ""),
	}
	c.ExternalURL = strings.TrimRight(env("API_EXTERNAL_URL", c.PublicURL+"/auth/v1"), "/")
	c.StorageDir = env("FILE_STORAGE_BACKEND_PATH", filepath.Join(c.DataDir, "storage"))
	c.SnippetsDir = env("SNIPPETS_MANAGEMENT_FOLDER", filepath.Join(c.DataDir, "snippets"))
	c.FunctionsDir = env("EDGE_FUNCTIONS_MANAGEMENT_FOLDER", filepath.Join(c.DataDir, "functions"))
	switch {
	case c.DBPassword == "" && !c.SQLite:
		return nil, errors.New("POSTGRES_PASSWORD is not set")
	case len(c.JWTSecret) < 32:
		return nil, errors.New("JWT_SECRET must have at least 32 characters")
	case c.DashboardPass == "":
		return nil, errors.New("DASHBOARD_PASSWORD is not set")
	}
	if c.AnonKey == "" {
		c.AnonKey = c.sign("anon")
	}
	if c.ServiceKey == "" {
		c.ServiceKey = c.sign("service_role")
	}
	return c, nil
}

func (c *Config) sign(role string) string {
	enc := base64.RawURLEncoding.EncodeToString
	now := time.Now().Unix()
	p, _ := json.Marshal(map[string]any{"role": role, "iss": "goatbase", "iat": now, "exp": now + 5*365*24*3600})
	s := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc(p)
	m := hmac.New(sha256.New, []byte(c.JWTSecret))
	m.Write([]byte(s))
	return s + "." + enc(m.Sum(nil))
}

// DSN returns the connection URL for one of the Supabase database roles.
func (c *Config) DSN(role, app string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(role, c.DBPassword), Host: c.DBHost + ":" + c.DBPort, Path: "/" + c.DBName}
	q := url.Values{"application_name": {app}}
	if m := os.Getenv("POSTGRES_SSLMODE"); m != "" {
		q.Set("sslmode", m)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// ExportAuthEnv maps the .env names to GoTrue's own, as docker-compose.yml
// does. GOTRUE_* variables that are already set are kept, so every GoTrue
// option can be used.
func (c *Config) ExportAuthEnv() {
	def := func(k, v string) {
		if _, ok := os.LookupEnv(k); !ok && v != "" {
			os.Setenv(k, v)
		}
	}
	def("API_EXTERNAL_URL", c.ExternalURL)
	def("GOTRUE_API_HOST", "127.0.0.1")
	def("PORT", "9999")
	def("GOTRUE_DB_DRIVER", "postgres")
	def("GOTRUE_DB_DATABASE_URL", c.DSN("supabase_auth_admin", "goatbase_auth"))
	def("GOTRUE_DB_MAX_POOL_SIZE", "10")
	def("GOTRUE_DB_MAX_IDLE_POOL_SIZE", "2")
	def("GOTRUE_DB_CONN_MAX_IDLE_TIME", "30s")
	def("GOTRUE_LOG_LEVEL", "warn")
	def("GOTRUE_SITE_URL", c.SiteURL)
	def("GOTRUE_URI_ALLOW_LIST", os.Getenv("ADDITIONAL_REDIRECT_URLS"))
	def("GOTRUE_DISABLE_SIGNUP", env("DISABLE_SIGNUP", "false"))
	def("GOTRUE_JWT_ADMIN_ROLES", "service_role")
	def("GOTRUE_JWT_AUD", "authenticated")
	def("GOTRUE_JWT_DEFAULT_GROUP_NAME", "authenticated")
	def("GOTRUE_JWT_EXP", strconv.Itoa(c.JWTExpiry))
	def("GOTRUE_JWT_SECRET", c.JWTSecret)
	def("GOTRUE_JWT_KEYS", c.JWTKeys)
	def("GOTRUE_JWT_ISSUER", c.ExternalURL)
	for _, m := range [][3]string{
		{"GOTRUE_EXTERNAL_EMAIL_ENABLED", "ENABLE_EMAIL_SIGNUP", "true"},
		{"GOTRUE_EXTERNAL_ANONYMOUS_USERS_ENABLED", "ENABLE_ANONYMOUS_USERS", "false"},
		{"GOTRUE_MAILER_AUTOCONFIRM", "ENABLE_EMAIL_AUTOCONFIRM", "false"},
		{"GOTRUE_EXTERNAL_PHONE_ENABLED", "ENABLE_PHONE_SIGNUP", "false"},
		{"GOTRUE_SMS_AUTOCONFIRM", "ENABLE_PHONE_AUTOCONFIRM", "false"},
		{"GOTRUE_SMTP_ADMIN_EMAIL", "SMTP_ADMIN_EMAIL", ""},
		{"GOTRUE_SMTP_HOST", "SMTP_HOST", ""},
		{"GOTRUE_SMTP_PORT", "SMTP_PORT", ""},
		{"GOTRUE_SMTP_USER", "SMTP_USER", ""},
		{"GOTRUE_SMTP_PASS", "SMTP_PASS", ""},
		{"GOTRUE_SMTP_SENDER_NAME", "SMTP_SENDER_NAME", ""},
		{"GOTRUE_MAILER_URLPATHS_INVITE", "MAILER_URLPATHS_INVITE", "/auth/v1/verify"},
		{"GOTRUE_MAILER_URLPATHS_CONFIRMATION", "MAILER_URLPATHS_CONFIRMATION", "/auth/v1/verify"},
		{"GOTRUE_MAILER_URLPATHS_RECOVERY", "MAILER_URLPATHS_RECOVERY", "/auth/v1/verify"},
		{"GOTRUE_MAILER_URLPATHS_EMAIL_CHANGE", "MAILER_URLPATHS_EMAIL_CHANGE", "/auth/v1/verify"},
	} {
		def(m[0], env(m[1], m[2]))
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// renamed reads GOATBASE_<k>, or the name it has in a Supabase .env file.
func renamed(k, def string) string { return env("GOATBASE_"+k, env("SUPABASE_"+k, def)) }

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return n
	}
	return def
}

func list(s string) (out []string) {
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return
}

func loadEnvFile(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("%s:%d: expected NAME=value", path, n)
		}
		k, v = strings.TrimSpace(strings.TrimPrefix(k, "export ")), strings.TrimSpace(v)
		if len(v) > 1 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return sc.Err()
}
