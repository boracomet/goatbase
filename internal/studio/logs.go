package studio

import (
	"html/template"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"goatbase/internal/logs"
)

var logViews = []struct{ path, name, service string }{
	{"edge-logs", "API Gateway", ""}, {"postgrest-logs", "PostgREST", "rest graphql"}, {"auth-logs", "Auth", "auth"},
	{"storage-logs", "Storage", "storage"}, {"realtime-logs", "Realtime", "realtime"}, {"edge-functions-logs", "Edge Functions", "functions"},
}

var logRanges = []struct {
	Key, Label string
	d          time.Duration
}{{"15m", "Last 15 minutes", 15 * time.Minute}, {"1h", "Last hour", time.Hour}, {"3h", "Last 3 hours", 3 * time.Hour}, {"24h", "Last 24 hours", 24 * time.Hour}}

func (s *Studio) logRoutes(p *gin.RouterGroup) {
	if s.svc.Logs == nil {
		return
	}
	var items []string
	views := logViews
	if s.lite != nil {
		views = views[:len(views)-1] // no Edge Functions
	}
	for _, v := range views {
		items = append(items, v.name, "/logs/"+v.path)
	}
	m := []MenuGroup{menu("Collections", items...)}
	p.GET("/logs", func(c *gin.Context) { c.Redirect(302, base+"/logs/edge-logs") })
	for _, v := range views {
		p.GET("/logs/"+v.path, func(c *gin.Context) {
			s.render(c, "logs", &Page{Title: v.name + " Logs", Section: "Logs", Rail: "Logs", Menu: cloneMenu(m), Data: s.loadLogs(c, v.service)})
		})
	}
}

func (s *Studio) loadLogs(c *gin.Context, service string) row {
	q, status, method := strings.ToLower(c.Query("q")), c.Query("status"), c.Query("method")
	rg := logRanges[1]
	for _, r := range logRanges {
		if r.Key == c.Query("range") {
			rg = r
		}
	}
	now := time.Now()
	from := now.Add(-rg.d)
	list := s.svc.Logs.List(1<<20, func(e *logs.Entry) bool {
		return e.Time.After(from) && (service == "" || strings.Contains(" "+service+" ", " "+e.Service+" ")) &&
			(status == "" || strconv.Itoa(e.Status/100) == status) && (method == "" || e.Method == method) &&
			(q == "" || strings.Contains(strings.ToLower(e.Path+"?"+e.Query+" "+e.IP+" "+strconv.Itoa(e.Status)), q))
	})
	type bar struct {
		OK, Bad, OKh, Badh int
		At                 string
	}
	bars, top := make([]bar, 60), 1
	for _, e := range list {
		b := &bars[min(59, int(e.Time.Sub(from)*60/rg.d))]
		if e.Status >= 400 {
			b.Bad++
		} else {
			b.OK++
		}
		top = max(top, b.OK+b.Bad)
	}
	for i := range bars {
		b := &bars[i]
		b.OKh, b.Badh = (b.OK*56+top-1)/top, (b.Bad*56+top-1)/top
		b.At = from.Add(rg.d * time.Duration(i) / 60).Format("15:04")
	}
	d := row{"bars": bars, "total": len(list), "q": c.Query("q"), "status": status, "method": method, "range": rg.Key, "ranges": logRanges, "kept": s.cfg.LogSize, "from": from.Format("02 Jan 15:04"), "to": now.Format("02 Jan 15:04")}
	if id, err := strconv.ParseUint(c.Query("log"), 10, 64); err == nil {
		for i := range list {
			if list[i].ID == id {
				d["sel"] = &list[i]
			}
		}
	}
	d["keep"] = template.URL(url.Values{"range": {rg.Key}, "status": {status}, "method": {method}, "q": {c.Query("q")}}.Encode())
	d["rows"] = list[:min(len(list), 200)]
	return d
}
