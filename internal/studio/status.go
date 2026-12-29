package studio

import (
	"context"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"goatbase/internal/logs"
	"goatbase/internal/release"
)

// What the command line reads from a running server.

var started = time.Now()

func (s *Studio) engine() string {
	if s.lite != nil {
		return "sqlite"
	}
	return "postgres"
}

func (s *Studio) statusRoutes(p *gin.RouterGroup) {
	p.GET("/_/status", func(c *gin.Context) {
		d, err := s.status(c)
		reply(c, d, err)
	})
	p.GET("/_/entries", func(c *gin.Context) {
		after, _ := strconv.ParseUint(c.Query("after"), 10, 64)
		n, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
		svc := c.Query("service")
		c.JSON(http.StatusOK, gin.H{"enabled": s.svc.Logs != nil, "entries": s.entries(min(max(n, 1), 1000), func(e *logs.Entry) bool {
			return e.ID > after && (svc == "" || e.Service == svc)
		})})
	})
}

func (s *Studio) entries(n int, match func(*logs.Entry) bool) []row {
	out := []row{}
	if s.svc.Logs == nil {
		return out
	}
	for _, e := range s.svc.Logs.List(n, match) {
		out = append(out, row{"id": e.ID, "time": e.Time.UTC().Format(time.RFC3339), "service": e.Service, "method": e.Method, "path": e.Path, "status": e.Status, "ms": float64(e.Duration.Microseconds()) / 1000, "ip": e.IP})
	}
	return out
}

func (s *Studio) status(ctx context.Context) (result, error) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	d := result{"version": release.Version, "engine": s.engine(), "url": s.cfg.PublicURL, "uptime": int(time.Since(started).Seconds()), "memory": m.Sys - m.HeapReleased}
	var r row
	if s.lite != nil {
		l, err := s.liteList(ctx, `select sqlite_version() as version, (select count(*) from auth.users where deleted_at is null) as users, (select count(*) from storage.buckets) as buckets,
 (select count(*) from storage.objects) as files, (select page_count * page_size from pragma_page_count(), pragma_page_size()) as size`)
		if err != nil {
			return nil, err
		}
		r = l[0]
		r["tables"] = len(s.liteTablesIn("public"))
	} else {
		var err error
		if r, err = s.one(ctx, `select current_setting('server_version') as version, (select count(*) from auth.users where deleted_at is null) as users, (select count(*) from storage.buckets) as buckets,
 (select count(*) from storage.objects) as files, pg_database_size(current_database()) as size,
 (select count(*) from pg_class c where c.relnamespace = 'public'::regnamespace and c.relkind in ('r','p','v','m','f')) as tables`); err != nil {
			return nil, err
		}
	}
	d["database"] = r
	return d, nil
}

// checkUpdate asks GitHub only when somebody presses the button.
func (s *Studio) checkUpdate(c *gin.Context) (result, error) {
	r, err := release.Latest(c)
	if err != nil {
		return nil, err
	}
	if !release.Newer(r.Tag, release.Version) {
		return done("GoatBase " + release.Version + " is up to date"), nil
	}
	how := `run "goatbase update"`
	if release.InContainer() {
		how = `run "sh update.sh" in the project folder`
	}
	return done("GoatBase " + r.Tag + " is available: " + how), nil
}
