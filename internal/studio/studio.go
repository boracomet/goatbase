// Package studio renders the dashboard with Go templates.
package studio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"goatbase/internal/config"
	"goatbase/internal/lite"
	"goatbase/internal/logs"
	"goatbase/web"
)

const base = "/project/default"

// Repo is the home of the project; guide its manual.
const (
	Repo  = "https://github.com/boracomet/goatbase"
	guide = "https://boracomet.github.io/goatbase/docs/#"
)

// Services are called in-process, with the service key.
type Services struct {
	Auth, Storage, Rest http.Handler
	Logs                *logs.Buffer
}

type Studio struct {
	cfg    *config.Config
	db     *pgxpool.Pool
	lite   *lite.Server // set instead of db in SQLite mode
	svc    Services
	h      *gin.Engine
	pages  map[string]*template.Template
	asset  string
	advice advice
}

func New(cfg *config.Config, db *pgxpool.Pool, svc Services) *Studio {
	return (&Studio{cfg: cfg, db: db, svc: svc}).build()
}

func (s *Studio) build() *Studio {
	s.pages = map[string]*template.Template{}
	static, _ := fs.Sub(web.FS, "static")
	s.asset = fingerprint(static)
	s.parse()

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery(), sameOrigin)
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	r.GET("/static/*path", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
		files.ServeHTTP(c.Writer, c.Request)
	})
	home := func(c *gin.Context) { c.Redirect(http.StatusTemporaryRedirect, base) }
	r.GET("/", home)
	r.GET("/project", home)
	r.GET("/account/me", func(c *gin.Context) {
		s.render(c, "screens", &Page{Title: "Preferences", Section: "Preferences", Menu: []MenuGroup{{Items: []MenuItem{{Name: "Preferences", Href: "/account/me"}}}}, Data: row{"view": "account"}})
	})
	p := r.Group(base)
	s.databaseRoutes(p)
	s.editorRoutes(p)
	s.sqlRoutes(p)
	s.serviceRoutes(p)
	s.screenRoutes(p)
	s.logRoutes(p)
	s.statusRoutes(p)
	r.NoRoute(func(c *gin.Context) {
		c.Status(http.StatusNotFound)
		s.render(c, "notfound", &Page{Title: "Page not found"})
	})
	s.h = r
	return s
}

func (s *Studio) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.h.ServeHTTP(w, r) }

// sameOrigin stops other sites from posting with the browser's saved
// basic-auth login.
func sameOrigin(c *gin.Context) {
	if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
		return
	}
	if site := c.GetHeader("Sec-Fetch-Site"); site == "same-origin" {
		return
	} else if site == "" {
		if o, err := url.Parse(c.GetHeader("Origin")); err == nil && o.Host != "" && o.Host == c.Request.Host {
			return
		}
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"message": "cross-origin request refused"})
}

func fingerprint(f fs.FS) string {
	h := sha256.New()
	fs.WalkDir(f, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := fs.ReadFile(f, p)
			h.Write(b)
		}
		return err
	})
	return hex.EncodeToString(h.Sum(nil))[:10]
}

// Page is what the layout needs; Data is for the page's own template.
type Page struct {
	Title, Section, Rail string
	Project              string
	Theme, ThemePref     string
	Path                 string
	Menu                 []MenuGroup
	Logs                 bool
	Advice               string // "ERROR" or "WARN" when the advisors found something
	Side                 bool   // the page has a side panel of its own
	Schema               string
	Schemas              []string
	Search               string
	Data                 any
}

type MenuGroup struct {
	Title string
	Items []MenuItem
	Exact bool // active only on its own page, not on pages below it
}
type MenuItem struct {
	Name, Href       string
	Active, External bool
	Beta             bool
	Integration      *integration // shown with its logo
}

func (s *Studio) parse() {
	funcs := s.funcs()
	common := template.Must(template.New("").Funcs(funcs).ParseFS(web.FS, "templates/*.html"))
	files, _ := fs.Glob(web.FS, "templates/pages/*.html")
	for _, f := range files {
		t := template.Must(template.Must(common.Clone()).ParseFS(web.FS, f))
		s.pages[strings.TrimSuffix(path.Base(f), ".html")] = t
	}
}

func (s *Studio) render(c *gin.Context, name string, p *Page) {
	p.Project, p.Path = "Default Project", c.Request.URL.Path
	p.ThemePref, _ = c.Cookie("theme")
	if p.ThemePref != "light" && p.ThemePref != "dark" {
		p.ThemePref = "system"
	}
	if p.Theme = p.ThemePref; p.Theme == "system" {
		p.Theme = "dark"
	}
	var active *MenuItem // the most exact match wins
	for _, g := range p.Menu {
		for i := range g.Items {
			it := &g.Items[i]
			if (p.Path == it.Href || !g.Exact && strings.HasPrefix(p.Path, it.Href+"/")) && (active == nil || len(it.Href) > len(active.Href)) {
				active = it
			}
		}
	}
	if active != nil {
		active.Active = true
	}
	if p.Logs = s.svc.Logs != nil; s.lite == nil {
		p.Advice = s.adviceLevel(c)
	}
	s.execute(c, name, "layout", p)
}

// fragment renders a dialog, sheet or menu that the browser asked for.
func (s *Studio) fragment(c *gin.Context, block string, data any) {
	s.execute(c, "fragments", block, data)
}

func (s *Studio) execute(c *gin.Context, page, block string, data any) {
	var b bytes.Buffer
	if err := s.pages[page].ExecuteTemplate(&b, block, data); err != nil {
		slog.Error("studio template", "page", page, "error", err)
		c.String(http.StatusInternalServerError, "The page could not be rendered.")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(c.Writer.Status(), "text/html; charset=utf-8", b.Bytes())
}

// fail shows a database or service error in place of the page.
func (s *Studio) fail(c *gin.Context, p *Page, err error) {
	p.Data = message(err)
	c.Status(http.StatusInternalServerError)
	s.render(c, "error", p)
}

func message(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		m := pg.Message
		if pg.Detail != "" {
			m += ". " + pg.Detail
		}
		if pg.Hint != "" {
			m += " (" + pg.Hint + ")"
		}
		return m
	}
	return err.Error()
}

type row = map[string]any

func (s *Studio) rows(ctx context.Context, sql string, args ...any) ([]row, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(r, pgx.RowToMap)
}

func (s *Studio) exec(ctx context.Context, sql string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if s.lite != nil {
		return s.lite.Exec(ctx, sql)
	}
	// The simple protocol runs several statements as one transaction.
	_, err := s.db.Exec(ctx, sql, pgx.QueryExecModeSimpleProtocol)
	return err
}

func ident(parts ...string) string { return pgx.Identifier(parts).Sanitize() }

func literal(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	q := "'" + strings.ReplaceAll(s, "'", "''") + "'"
	if strings.Contains(s, `\`) {
		q = " E" + strings.ReplaceAll(q, `\`, `\\`)
	}
	return q
}
