// Package gateway does what Envoy does in the official setup: API keys, CORS,
// path rewriting and the dashboard password, in front of the services.
package gateway

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"goatbase/internal/config"
	"goatbase/internal/logs"
)

// Services are the handlers behind the gateway. Every handler sees the path
// without its public prefix. A nil service answers 503.
type Services struct {
	Logs                                *logs.Buffer // nil: requests are not recorded
	Auth, Rest, Realtime, Storage, Meta http.Handler
	Studio                              http.Handler // keeps the full path
	MCP                                 http.Handler // for AI tools, with the secret key
}

const sandbox = "default-src 'none'; media-src 'self'; style-src 'unsafe-inline'; sandbox"

// openAuth lists the Auth endpoints that browsers and identity providers open
// without an API key.
var openAuth = regexp.MustCompile(`^/(verify|callback|authorize|\.well-known/(jwks\.json|oauth-authorization-server|openid-configuration)|sso/saml/(acs|metadata))(/|$)|^/oauth/(authorize|clients/register|token|userinfo)$`)

type gw struct {
	cfg       *config.Config
	translate bool // the opaque sb_ keys are configured
}

func New(cfg *config.Config, s Services) http.Handler {
	g := &gw{cfg: cfg, translate: cfg.SecretKey != "" && cfg.PublishableKey != "" && cfg.ServiceKeyAsym != "" && cfg.AnonKeyAsym != ""}
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
	if s.Logs != nil {
		r.Use(s.Logs.Middleware)
	}
	r.RedirectTrailingSlash, r.RedirectFixedPath, r.HandleMethodNotAllowed = false, false, false
	r.UseRawPath, r.UnescapePathValues = true, false

	open := []gin.HandlerFunc{cors(nil), g.keys}
	auth := mount("/auth/v1", s.Auth)
	r.Any("/.well-known/oauth-authorization-server/auth/v1", append(open, func(c *gin.Context) {
		c.Request.URL.Path, c.Request.URL.RawPath = "/.well-known/oauth-authorization-server", ""
		serve(s.Auth, c)
	})...)
	guarded := []gin.HandlerFunc{cors(nil), g.keys, g.requireKey}
	r.Any("/auth/v1/*path", cors(nil), g.keys, func(c *gin.Context) {
		if !openAuth.MatchString(c.Param("path")) {
			g.requireKey(c)
		}
	}, auth)
	r.Any("/rest/v1/*path", append([]gin.HandlerFunc{sandboxed}, append(guarded, g.openAPIOnlyForService, mount("/rest/v1", s.Rest))...)...)
	graphql := func(c *gin.Context) {
		c.Request.URL.Path, c.Request.URL.RawPath = "/rpc/graphql", ""
		if c.GetHeader("Content-Profile") == "" {
			c.Request.Header.Set("Content-Profile", "graphql_public")
		}
		serve(s.Rest, c)
	}
	r.Any("/graphql/v1", append(guarded, graphql)...)
	r.Any("/graphql/v1/*path", append(guarded, graphql)...)
	r.Any("/realtime/v1/*path", append(guarded, func(c *gin.Context) {
		if p := c.Param("path"); strings.HasPrefix(p, "/api/openapi") || strings.HasPrefix(p, "/api/tenants") {
			c.String(403, "RBAC: access denied")
			return
		}
		mount("/realtime/v1", s.Realtime)(c)
	})...)
	r.Any("/storage/v1/*path", append([]gin.HandlerFunc{sandboxed}, append(open, mount("/storage/v1", s.Storage))...)...)
	r.Any("/functions/v1/*path", sandboxed, g.functions())
	r.Any("/pg/*path", cors(regexp.MustCompile(`^(`+regexp.QuoteMeta(cfg.PublicURL)+`|https?://(localhost|127\.0\.0\.1)(:[0-9]+)?)$`)), g.keys, g.requireKey, g.serviceOnly, mount("/pg", s.Meta))
	deny := func(c *gin.Context) { c.String(403, "RBAC: access denied") }
	r.Any("/mcp", g.keys, g.requireSecret, func(c *gin.Context) { serve(s.MCP, c) })
	r.Any("/api/mcp", deny)
	r.NoRoute(g.dashboard, func(c *gin.Context) {
		c.Status(200) // gin presets 404 for NoRoute
		serve(s.Studio, c)
	})
	return r
}

func serve(h http.Handler, c *gin.Context) {
	if h == nil {
		c.String(503, "service is not enabled")
		return
	}
	h.ServeHTTP(c.Writer, c.Request)
}

func mount(prefix string, h http.Handler) gin.HandlerFunc {
	return func(c *gin.Context) {
		u := c.Request.URL
		u.Path = strings.TrimPrefix(u.Path, prefix)
		u.RawPath = strings.TrimPrefix(u.RawPath, prefix)
		if c.GetHeader("X-Forwarded-Host") == "" {
			c.Request.Header.Set("X-Forwarded-Host", c.Request.Host)
		}
		if c.GetHeader("X-Forwarded-Prefix") == "" {
			c.Request.Header.Set("X-Forwarded-Prefix", prefix)
		}
		serve(h, c)
	}
}

// corsWriter makes sure that the gateway's CORS headers replace the ones a
// service sets itself.
type corsWriter struct {
	gin.ResponseWriter
	origin string
	done   bool
}

func (w *corsWriter) fix() {
	if !w.done {
		w.done = true
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", w.origin)
		h.Set("Access-Control-Expose-Headers", "*")
	}
}
func (w *corsWriter) WriteHeader(code int)        { w.fix(); w.ResponseWriter.WriteHeader(code) }
func (w *corsWriter) WriteHeaderNow()             { w.fix(); w.ResponseWriter.WriteHeaderNow() }
func (w *corsWriter) Write(b []byte) (int, error) { w.fix(); return w.ResponseWriter.Write(b) }
func (w *corsWriter) WriteString(s string) (int, error) {
	w.fix()
	return w.ResponseWriter.WriteString(s)
}

// Unwrap lets a service set deadlines on the connection.
func (w *corsWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *corsWriter) Flush()                      { w.fix(); w.ResponseWriter.Flush() }

// cors answers preflights and labels responses. allowed nil means any origin.
func cors(allowed *regexp.Regexp) gin.HandlerFunc {
	return func(c *gin.Context) {
		o := c.GetHeader("Origin")
		if o == "" || (allowed != nil && !allowed.MatchString(o)) {
			return
		}
		if c.Request.Method == http.MethodOptions && c.GetHeader("Access-Control-Request-Method") != "" {
			h := c.Writer.Header()
			h.Set("Access-Control-Allow-Origin", o)
			h.Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS,HEAD,CONNECT,TRACE")
			// "*" does not cover Authorization, so name what was asked for.
			if rh := c.GetHeader("Access-Control-Request-Headers"); rh != "" {
				h.Set("Access-Control-Allow-Headers", rh)
			} else {
				h.Set("Access-Control-Allow-Headers", "*")
			}
			h.Set("Access-Control-Max-Age", "3600")
			c.AbortWithStatus(http.StatusOK)
			return
		}
		c.Writer = &corsWriter{ResponseWriter: c.Writer, origin: o}
	}
}

func sandboxed(c *gin.Context) { c.Header("Content-Security-Policy", sandbox) }

func (g *gw) swap(k string) string {
	if g.translate && k != "" {
		switch k {
		case g.cfg.SecretKey:
			return g.cfg.ServiceKeyAsym
		case g.cfg.PublishableKey:
			return g.cfg.AnonKeyAsym
		}
	}
	return k
}

// keys copies ?apikey= into the header, turns opaque keys into JWTs and uses
// the key as Authorization when the client sent no JWT of its own.
func (g *gw) keys(c *gin.Context) {
	h := c.Request.Header
	if strings.Contains(c.Request.URL.RawQuery, "apikey=") {
		q := c.Request.URL.Query()
		if k := q.Get("apikey"); k != "" {
			if h.Get("apikey") == "" {
				h.Set("apikey", k)
			}
			if t := g.swap(k); t != k {
				h.Set("apikey", t)
				q.Set("apikey", t)
				c.Request.URL.RawQuery = q.Encode()
			}
		}
	}
	k := g.swap(h.Get("apikey"))
	if k == "" {
		return
	}
	h.Set("apikey", k)
	a := h.Get("Authorization")
	if len(a) < 8 || !strings.EqualFold(a[:7], "bearer ") || strings.HasPrefix(a[7:], "sb_") {
		if !strings.HasPrefix(a, "AWS4-HMAC-SHA256") {
			h.Set("Authorization", "Bearer "+strings.TrimPrefix(k, "Bearer "))
		}
	}
}

func eq(a, b string) bool {
	return b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (g *gw) isService(c *gin.Context) bool {
	k := c.GetHeader("apikey")
	return eq(k, g.cfg.ServiceKey) || eq(k, g.cfg.ServiceKeyAsym)
}

func (g *gw) requireKey(c *gin.Context) {
	k := c.GetHeader("apikey")
	if !g.isService(c) && !eq(k, g.cfg.AnonKey) && !eq(k, g.cfg.AnonKeyAsym) {
		c.Data(401, "text/plain", []byte("Unauthorized"))
		c.Abort()
	}
}

// requireSecret takes the secret key as a bearer token too, the only form that
// most AI tools can send. Browsers get no CORS headers.
func (g *gw) requireSecret(c *gin.Context) {
	if t, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer "); ok && c.GetHeader("apikey") == "" {
		c.Request.Header.Set("apikey", g.swap(strings.TrimSpace(t)))
	}
	if !g.isService(c) && !eq(c.GetHeader("apikey"), g.cfg.SecretKey) {
		c.Header("WWW-Authenticate", "Bearer")
		c.AbortWithStatusJSON(401, gin.H{"message": "Send a secret key: Authorization: Bearer <key>"})
	}
}

func (g *gw) serviceOnly(c *gin.Context) {
	if !g.isService(c) {
		c.String(403, "RBAC: access denied")
		c.Abort()
	}
}

func (g *gw) openAPIOnlyForService(c *gin.Context) {
	if c.Param("path") == "/" {
		g.serviceOnly(c)
	}
}

// functions forwards to the edge runtime, which handles CORS and JWTs itself.
func (g *gw) functions() gin.HandlerFunc {
	notFound := func(c *gin.Context, status int, code, msg string) {
		c.Header("sb-error-code", code)
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Headers", "authorization, x-client-info, apikey")
		c.Header("Access-Control-Expose-Headers", "sb-error-code")
		b, _ := json.Marshal(gin.H{"code": code, "message": msg})
		c.Data(status, "application/json", b)
	}
	var proxy *httputil.ReverseProxy
	if g.cfg.FunctionsURL != "" {
		if u, err := url.Parse(g.cfg.FunctionsURL); err == nil {
			proxy = &httputil.ReverseProxy{
				Rewrite: func(r *httputil.ProxyRequest) {
					r.SetURL(u)
					r.SetXForwarded()
				},
				FlushInterval: -1,
				Transport:     &http.Transport{ResponseHeaderTimeout: 410 * time.Second, MaxIdleConnsPerHost: 16},
				ModifyResponse: func(r *http.Response) error {
					r.Header.Del("Content-Security-Policy") // sandboxed has set ours
					return nil
				},
			}
		}
	}
	return func(c *gin.Context) {
		if proxy == nil {
			notFound(c, 503, "BOOT_ERROR", "Edge Functions are not enabled")
			return
		}
		if c.Param("path") == "/_internal/metrics" {
			notFound(c, 404, "NOT_FOUND", "Requested function was not found")
			return
		}
		h := c.Request.Header
		h.Del("sb-api-key")
		if g.translate {
			key, bearer := h.Get("apikey"), ""
			if a := h.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
				bearer = strings.TrimSpace(a[7:])
			}
			if strings.HasPrefix(bearer, "sb_") {
				if key != "" && key != bearer {
					c.Header("Access-Control-Allow-Origin", "*")
					c.String(401, "Conflicting API keys")
					return
				}
				key = bearer
			}
			if strings.HasPrefix(key, "sb_") {
				t := g.swap(key)
				if t == key {
					c.Header("Access-Control-Allow-Origin", "*")
					c.String(401, "Invalid API key")
					return
				}
				h.Set("sb-api-key", t)
			}
		}
		u := c.Request.URL
		u.Path, u.RawPath = strings.TrimPrefix(u.Path, "/functions/v1"), strings.TrimPrefix(u.RawPath, "/functions/v1")
		proxy.ServeHTTP(c.Writer, c.Request)
	}
}

// dashboard protects Studio with HTTP basic auth.
func (g *gw) dashboard(c *gin.Context) {
	u, p, ok := c.Request.BasicAuth()
	if !ok || !eq(u, g.cfg.DashboardUser) || !eq(p, g.cfg.DashboardPass) {
		c.Header("WWW-Authenticate", `Basic realm="`+strings.ReplaceAll(c.Request.Host, `"`, "")+`"`)
		c.String(401, "User authentication failed. Missing username and password.")
		c.Abort()
		return
	}
	c.Request.Header.Del("Authorization")
}
